//go:build linux

package system

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// passThrough writes a stub that records its arguments, drops them up to and including the marker and runs the rest.
func passThrough(t *testing.T, name, marker string) (stub, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	stub, argsFile = filepath.Join(dir, name), filepath.Join(dir, name+".args")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n" +
		"while [ \"$1\" != '" + marker + "' ]; do shift; done\nshift\nexec \"$@\"\n"
	if err := os.WriteFile(stub, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	return stub, argsFile
}

func TestExecThumbnailerRunsTheToolAsTheThumbnailAccount(t *testing.T) {
	sudo, sudoArgs := passThrough(t, "sudo", "--")
	setpriv, setprivArgs := passThrough(t, "setpriv", "--no-new-privs")
	tool, toolArgs := stubTool(t, copyToOutput)
	e := &ExecThumbnailer{Vips: tool, Sudo: sudo, Setpriv: setpriv, RunAs: "filebox-thumb"}

	data, err := e.Render(context.Background(), openTemp(t, "a.jpg", []byte("picture bytes")), PhotoImage, ThumbSide)
	if err != nil || string(data) != "picture bytes" {
		t.Fatalf("the picture must come back through descriptor 3 and the output file, got %q, %v", data, err)
	}

	got, _ := os.ReadFile(sudoArgs)
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if strings.Join(lines[:6], " ") != "-n -u filebox-thumb -- env -i" {
		t.Fatalf("sudo must switch to the account without asking for a password, got %q", lines)
	}
	for _, want := range []string{"VIPS_BLOCK_UNTRUSTED=1", "LC_ALL=C", "OMP_NUM_THREADS=1"} {
		if !strings.Contains(string(got), "\n"+want+"\n") {
			t.Fatalf("the cleared environment must be set again with %s, got %q", want, lines)
		}
	}
	if !strings.Contains(string(got), "\n"+setpriv+"\n--no-new-privs\n") {
		t.Fatalf("setpriv must stop the tool from gaining privileges, got %q", lines)
	}
	if priv, _ := os.ReadFile(setprivArgs); !strings.Contains(string(priv), tool+"\n") {
		t.Fatalf("setpriv must run the tool, got %q", priv)
	}
	if args, _ := os.ReadFile(toolArgs); !strings.Contains(string(args), vipsSource+"\n") {
		t.Fatalf("the tool must get its usual arguments, got %q", args)
	}
}

func TestExecThumbnailerLetsTheThumbnailAccountWriteButNotListItsFolder(t *testing.T) {
	sudo, _ := passThrough(t, "sudo", "--")
	report := filepath.Join(t.TempDir(), "mode")
	tool, _ := stubTool(t, `for last; do :; done
out=${last%%\[*}
stat -c %a "$(dirname "$out")" > '`+report+`'
cat <&3 > "$out"
`)
	e := &ExecThumbnailer{Vips: tool, Sudo: sudo, Setpriv: "/nonexistent/setpriv", RunAs: "filebox-thumb"}
	if _, err := e.Render(context.Background(), openTemp(t, "a.jpg", []byte("x")), PhotoImage, ThumbSide); err != nil {
		t.Fatal(err)
	}
	if mode, _ := os.ReadFile(report); strings.TrimSpace(string(mode)) != "733" {
		t.Fatalf("got mode %q", mode)
	}

	e.RunAs = ""
	if _, err := e.Render(context.Background(), openTemp(t, "a.jpg", []byte("x")), PhotoImage, ThumbSide); err != nil {
		t.Fatal(err)
	}
	if mode, _ := os.ReadFile(report); strings.TrimSpace(string(mode)) != "700" {
		t.Fatalf("without another account the folder stays private, got mode %q", mode)
	}
}

func TestExecThumbnailerWithoutSudoReportsAMissingTool(t *testing.T) {
	tool, argsFile := stubTool(t, copyToOutput)
	e := &ExecThumbnailer{Vips: tool, Sudo: "/nonexistent/sudo", RunAs: "filebox-thumb"}
	if _, err := e.Render(context.Background(), openTemp(t, "a.jpg", []byte("x")), PhotoImage, ThumbSide); !errors.Is(err, ErrToolMissing) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(argsFile); err == nil {
		t.Fatal("the tool must not run as the panel when sudo is missing")
	}
}

func TestExecThumbnailerReadsOnlyAPlainFileTheToolWrote(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "portal-key.pem")
	if err := os.WriteFile(secret, []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"a link out of its folder": "for last; do :; done\nln -s '" + secret + "' \"${last%%\\[*}\"\n",
		"a FIFO":                   "for last; do :; done\nmkfifo \"${last%%\\[*}\"\n",
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			tool, _ := stubTool(t, script)
			e := &ExecThumbnailer{Vips: tool}
			start := time.Now()
			data, err := e.Render(context.Background(), openTemp(t, "a.jpg", []byte("x")), PhotoImage, ThumbSide)
			if !errors.Is(err, ErrBadMedia) || strings.Contains(string(data), "PRIVATE") {
				t.Fatalf("got %q, %v", data, err)
			}
			if time.Since(start) > 10*time.Second {
				t.Fatalf("took %s", time.Since(start))
			}
		})
	}
}

func TestExecThumbnailerAsksSudoToStopTheToolOnCancel(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "terminated")
	sudo := filepath.Join(dir, "sudo")
	body := "#!/bin/sh\ntrap 'touch " + marker + "; exit 143' TERM\nsleep 60 &\nwait\n"
	if err := os.WriteFile(sudo, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	tool, _ := stubTool(t, copyToOutput)
	e := &ExecThumbnailer{Vips: tool, Sudo: sudo, RunAs: "filebox-thumb", Timeout: 300 * time.Millisecond}
	_, err := e.Render(context.Background(), openTemp(t, "a.jpg", []byte("x")), PhotoImage, ThumbSide)
	if !errors.Is(err, ErrBadMedia) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("sudo must get SIGTERM to pass on, since the panel may not kill the tool: %v", err)
	}
}
