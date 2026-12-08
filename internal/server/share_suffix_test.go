package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestShareTypedNamesGetARandomSuffix(t *testing.T) {
	h := newShareHarness(t)
	h.seed(t)
	h.portal.suffixShareName = withRandomSuffix

	suffixed := regexp.MustCompile(`^fotos-[` + tvShareAlphabet + `]{8}$`)
	amys := h.mustCreate(t, h.amy, "Fotos", "notes.txt")
	bobs := h.mustCreate(t, h.bob, "fotos", "secret.txt")
	if !suffixed.MatchString(amys.Name) || !suffixed.MatchString(bobs.Name) || amys.Name == bobs.Name {
		t.Fatalf("names must be the typed word plus a random suffix, got %q and %q", amys.Name, bobs.Name)
	}
	if rec := h.visit("GET", "/fotos/download"); rec.Code != http.StatusNotFound {
		t.Fatalf("the typed word alone must not reach the link, got %d", rec.Code)
	}
	if rec := h.visit("GET", "/"+amys.Name+"/download"); rec.Code != http.StatusOK || rec.Body.String() != "hello notes" {
		t.Fatalf("the full name must reach the link, got %d: %s", rec.Code, rec.Body)
	}

	longest := h.mustCreate(t, h.amy, strings.Repeat("x", customShareNameMax), "notes.txt")
	if len(longest.Name) != shareNameMax {
		t.Fatalf("the longest typed name must fill the name exactly, got %q", longest.Name)
	}
	if rec := h.create(h.amy, strings.Repeat("x", customShareNameMax+1), "notes.txt", ""); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), codeShareNameInvalid) {
		t.Fatalf("a name with no room for the suffix must be refused, got %d: %s", rec.Code, rec.Body)
	}
}

func TestShareExpiresAfterSevenDaysUnlessToldOtherwise(t *testing.T) {
	h := newShareHarness(t)
	h.seed(t)

	view := h.mustCreate(t, h.amy, "default-expiry", "notes.txt")
	if view.Expires == nil || !view.Expires.Equal(shareEpochTime.Add(7*24*time.Hour)) {
		t.Fatalf("a link made without an expiry must expire after 7 days, got %v", view.Expires)
	}

	rec := h.create(h.amy, "kept", "notes.txt", "never")
	var kept shareView
	if err := json.Unmarshal(rec.Body.Bytes(), &kept); err != nil || rec.Code != http.StatusCreated || kept.Expires != nil {
		t.Fatalf("never must still be possible when chosen, got %d: %s", rec.Code, rec.Body)
	}

	h.advance(7*24*time.Hour + time.Second)
	if rec := h.visit("GET", "/default-expiry/download"); rec.Code == http.StatusOK {
		t.Fatal("the default link must stop working after 7 days")
	}
	if rec := h.visit("GET", "/kept/download"); rec.Code != http.StatusOK {
		t.Fatalf("a link chosen to never expire must keep working, got %d", rec.Code)
	}
}
