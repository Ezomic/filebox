#!/usr/bin/env bash
# Runs deploy/filebox-update in a sandbox against fake releases served over local HTTP. cosign is a stub whose
# "bundle" names the signer and the file's sha256, so a file changed after signing, or signed by the wrong workflow
# run, fails verification as it would with the real one. Checks that nothing is unpacked or run unless every file is
# signed and matches its checksum, and that the pinned cosign is checked before it is used.
# Run from anywhere: deploy/test/update.sh
# The checks are strings that check() evals, so their variables expand late on purpose.
# shellcheck disable=SC2001,SC2016,SC2034,SC2154,SC2317
set -uo pipefail

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
DEPLOY=$(dirname "$HERE")
T=$(mktemp -d)
PIDS=()
trap 'for p in "${PIDS[@]}"; do kill "$p" 2>/dev/null; done; rm -rf "$T"' EXIT
mkdir -p "$T/stubs" "$T/bin" "$T/libexec" "$T/backups" "$T/rel"
WORKFLOW=https://github.com/Ezomic/filebox/.github/workflows/release.yml
COSIGN_VERSION=$(sed -n 's/^COSIGN_VERSION=//p' "$DEPLOY/filebox-update")
FILES="filebox-panel filebox-panel.sha256 deploy.tar.gz deploy.tar.gz.sha256"

cat >"$T/cosign" <<EOF
#!/bin/bash
echo "cosign \$* TUF_ROOT=\${TUF_ROOT:-}" >>"$T/cosign.log"
[ "\$1" = verify-blob ] || exit 2
shift
bundle="" identity="" issuer=""
while [ \$# -gt 1 ]; do
	case \$1 in
	--bundle) bundle=\$2; shift ;;
	--certificate-identity-regexp) identity=\$2; shift ;;
	--certificate-oidc-issuer) issuer=\$2; shift ;;
	*) echo "unexpected flag \$1" >&2; exit 2 ;;
	esac
	shift
done
read -r signer sum <"\$bundle" || { echo "unreadable bundle" >&2; exit 1; }
[ "\$issuer" = https://token.actions.githubusercontent.com ] || { echo "wrong issuer" >&2; exit 1; }
grep -qE -- "\$identity" <<<"\$signer" || { echo "none of the expected identities matched" >&2; exit 1; }
[ "\$sum" = "\$(sha256sum <"\$1" | cut -d' ' -f1)" ] || { echo "invalid signature" >&2; exit 1; }
EOF
COSIGN_SUM=$(sha256sum <"$T/cosign" | cut -d' ' -f1)
mkdir -p "$T/rel/cosign/$COSIGN_VERSION"
cp "$T/cosign" "$T/rel/cosign/$COSIGN_VERSION/cosign-linux-amd64"

sign() { # sign <file> <ref>
	echo "$WORKFLOW@$2 $(sha256sum <"$1" | cut -d' ' -f1)" >"$1.sigstore.json"
}

# make_release <name> <tag> [signer ref]: no signer ref means a release from before signing.
make_release() {
	local d=$T/rel/$1/download/$2 f
	mkdir -p "$d/deploy"
	printf '#!/bin/sh\necho %s\n' "$2" >"$d/filebox-panel"
	cat >"$d/deploy/setup.sh" <<EOF
#!/bin/bash
echo "setup ran FILEBOX_UPDATE=\$FILEBOX_UPDATE \$*" >>"$T/setup.log"
EOF
	(cd "$d" && tar -czf deploy.tar.gz deploy && rm -rf deploy && sha256sum filebox-panel >filebox-panel.sha256 &&
		sha256sum deploy.tar.gz >deploy.tar.gz.sha256)
	if [ -n "${3:-}" ]; then
		for f in $FILES; do sign "$d/$f" "$3"; done
	fi
}
make_release good v1.2.3 refs/tags/v1.2.3
make_release manual v1.2.4 refs/heads/main
make_release old v0.9.0
make_release partial v1.2.3 refs/tags/v1.2.3
rm "$T/rel/partial/download/v1.2.3/deploy.tar.gz.sigstore.json"
# Both the bundle and its checksum replaced: the checksum alone cannot tell.
make_release tampered v1.2.3 refs/tags/v1.2.3
d=$T/rel/tampered/download/v1.2.3
echo evil >"$d/deploy.tar.gz"
(cd "$d" && sha256sum deploy.tar.gz >deploy.tar.gz.sha256)
make_release branch v1.2.3 refs/heads/evil
make_release replayed v1.2.5 refs/tags/v1.2.2
make_release otherrepo v1.2.3 refs/tags/v1.2.3
for f in $FILES; do sed -i 's#Ezomic/filebox#someone/filebox#' "$T/rel/otherrepo/download/v1.2.3/$f.sigstore.json"; done
make_release badsum v1.2.3 refs/tags/v1.2.3
d=$T/rel/badsum/download/v1.2.3
echo "0000000000000000000000000000000000000000000000000000000000000000  deploy.tar.gz" >"$d/deploy.tar.gz.sha256"
sign "$d/deploy.tar.gz.sha256" refs/tags/v1.2.3

port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
(cd "$T/rel" && exec python3 -m http.server "$port" --bind 127.0.0.1 >"$T/http.log" 2>&1) &
PIDS+=($!)
URL=http://127.0.0.1:$port
for _ in $(seq 50); do curl -s -o /dev/null "$URL/" && break; sleep 0.1; done

sed -e "s#^BACKUP_DIR=.*#BACKUP_DIR=$T/backups#" \
	-e "s#^BIN=.*#BIN=$T/bin/filebox-panel#" \
	-e "s#^COSIGN=.*#COSIGN=$T/libexec/filebox-cosign#" \
	-e "s#^COSIGN_SHA256=.*#COSIGN_SHA256=$COSIGN_SUM#" \
	-e "s#^COSIGN_RELEASES=.*#COSIGN_RELEASES=$URL/cosign#" "$DEPLOY/filebox-update" >"$T/filebox-update"
chmod +x "$T/filebox-update"
for v in BACKUP_DIR BIN COSIGN COSIGN_SHA256 COSIGN_RELEASES; do
	grep -q "^$v=.*$T\|^$v=$COSIGN_SUM\|^$v=$URL" "$T/filebox-update" || {
		echo "could not sandbox $v in filebox-update"
		exit 1
	}
done

stub() { printf '#!/bin/sh\necho "%s $*" >>"%s/calls.log"\n%s\n' "$1" "$T" "${2:-exit 0}" >"$T/stubs/$1"; chmod +x "$T/stubs/$1"; }
stub systemctl
stub id 'echo 0'
# install without ownership flags (the sandbox may not run as root)
cat >"$T/stubs/install" <<'EOF'
#!/bin/bash
args=()
while [ $# -gt 0 ]; do
	case $1 in -o|-g) shift 2 ;; *) args+=("$1"); shift ;; esac
done
exec /usr/bin/install "${args[@]}"
EOF
chmod +x "$T/stubs/install"
export PATH="$T/stubs:$PATH"

fails=0
check() { if eval "$2"; then echo "ok   - $1"; else echo "FAIL - $1"; fails=$((fails + 1)); fi; }

run() { # run <release name> <args...>: fresh panel v1.0.0, no setup log, then filebox-update; prints its output
	local name=$1
	shift
	printf '#!/bin/sh\necho v1.0.0\n' >"$T/bin/filebox-panel"
	chmod +x "$T/bin/filebox-panel"
	rm -f "$T/setup.log" "$T/cosign.log" "$T/backups/filebox-panel.prev"
	RELEASES=$URL/$name "$T/filebox-update" "$@" 2>&1
	echo "exit $?"
}
untouched() {
	[ ! -e "$T/setup.log" ] && [ ! -e "$T/backups/filebox-panel.prev" ]
}

echo "--- a release from a tag push"
out=$(run good v1.2.3)
echo "$out" | sed 's/^/    /'
check "succeeds" '[[ $out == *"exit 0"* ]]'
check "runs setup from the release" 'grep -q "setup ran FILEBOX_UPDATE=1 .*/filebox-panel$" "$T/setup.log"'
check "keeps the old binary" '[ -s "$T/backups/filebox-panel.prev" ]'
check "installs the pinned cosign first" '[ "$(sha256sum <"$T/libexec/filebox-cosign" | cut -d" " -f1)" = "$COSIGN_SUM" ] && [ -x "$T/libexec/filebox-cosign" ]'
check "verifies all four files" '[ "$(grep -c "^cosign verify-blob" "$T/cosign.log")" = 4 ]'
expected='^https://github\.com/Ezomic/filebox/\.github/workflows/release\.yml@refs/(tags/v1\.2\.3|heads/main)$'
check "with the tag-bound identity and the GitHub issuer" 'grep -qF -- "--certificate-identity-regexp $expected --certificate-oidc-issuer https://token.actions.githubusercontent.com" "$T/cosign.log"'
check "with a trust root cache of its own" 'grep -q "TUF_ROOT=/.*/tuf$" "$T/cosign.log"'

echo "--- a release made by hand from main"
out=$(run manual v1.2.4)
check "succeeds" '[[ $out == *"exit 0"* ]] && [ -e "$T/setup.log" ]'

for c in "old:has no signature for filebox-panel:a release from before signing" \
	"partial:has no signature for deploy.tar.gz:a missing bundle" \
	"tampered:deploy.tar.gz of release v1.2.3 is not signed by the filebox release workflow:a bundle replaced together with its checksum" \
	"branch:is not signed by the filebox release workflow:a release signed from another branch" \
	"otherrepo:is not signed by the filebox release workflow:a release signed by another repository" \
	"badsum:checksum mismatch:a signed release whose checksum does not match"; do
	name=${c%%:*}
	rest=${c#*:}
	msg=${rest%%:*}
	what=${rest#*:}
	tag=v1.2.3
	[ "$name" = old ] && tag=v0.9.0
	echo "--- refused: $what"
	out=$(run "$name" "$tag")
	check "fails with: $msg" '[[ $out == *"$msg"* && $out != *"exit 0"* ]]'
	check "nothing unpacked, run or backed up" 'untouched'
done

echo "--- refused: a signature from another release under a new tag"
out=$(run replayed v1.2.5)
check "fails" '[[ $out == *"filebox-panel of release v1.2.5 is not signed"* && $out != *"exit 0"* ]] && untouched'

echo "--- an installed cosign that does not match the pin is replaced"
echo "#!/bin/sh" >"$T/libexec/filebox-cosign"
out=$(run good v1.2.3)
check "downloads the pinned one and succeeds" '[[ $out == *"Installing cosign"* && $out == *"exit 0"* ]] && [ "$(sha256sum <"$T/libexec/filebox-cosign" | cut -d" " -f1)" = "$COSIGN_SUM" ]'

echo "--- the cosign download does not match the pin"
echo "#!/bin/sh" >"$T/libexec/filebox-cosign"
mv "$T/rel/cosign/$COSIGN_VERSION/cosign-linux-amd64" "$T/cosign.good"
printf '#!/bin/sh\nexit 0\n' >"$T/rel/cosign/$COSIGN_VERSION/cosign-linux-amd64"
out=$(run good v1.2.3)
check "fails before verifying or running anything" '[[ $out == *"does not match its pinned checksum"* && $out != *"exit 0"* ]] && untouched && [ ! -e "$T/cosign.log" ]'
check "and the tampered cosign is not installed" '[ "$(cat "$T/libexec/filebox-cosign")" = "#!/bin/sh" ]'
mv "$T/cosign.good" "$T/rel/cosign/$COSIGN_VERSION/cosign-linux-amd64"

echo "--- install-cosign, as setup.sh runs it"
rm -f "$T/libexec/filebox-cosign"
out=$("$T/filebox-update" install-cosign 2>&1; echo "exit $?")
check "installs it" '[[ $out == *"exit 0"* ]] && [ -x "$T/libexec/filebox-cosign" ]'
out=$("$T/filebox-update" install-cosign 2>&1; echo "exit $?")
check "and does nothing when it is already there" '[[ $out == "exit 0" ]]'

echo "--- rollback needs no release and no signature"
printf '#!/bin/sh\necho v0.9.0\n' >"$T/backups/filebox-panel.prev"
out=$(RELEASES=http://127.0.0.1:1 "$T/filebox-update" rollback 2>&1; echo "exit $?")
check "puts the previous binary back" '[[ $out == *"Rolled back to v0.9.0."* && $out == *"exit 0"* ]]'

echo
[ "$fails" = 0 ] && echo "ALL PASSED" || echo "$fails FAILED"
exit "$fails"
