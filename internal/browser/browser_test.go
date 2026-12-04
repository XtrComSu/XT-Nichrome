package browser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindChromiumRejectsVivaldi(t *testing.T) {
	tmp := t.TempDir()
	fakeVivaldi := filepath.Join(tmp, "vivaldi")
	if err := os.WriteFile(fakeVivaldi, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	vivaldiLink := filepath.Join(tmp, "google-chrome")
	if err := os.Symlink(fakeVivaldi, vivaldiLink); err != nil {
		t.Fatal(err)
	}
	if isRealChromiumBinary(vivaldiLink) {
		t.Fatalf("expected symlink to vivaldi to be rejected")
	}

	got := FindChromium()
	if got != "" && strings.Contains(strings.ToLower(got), "vivaldi") {
		t.Fatalf("FindChromium returned vivaldi binary: %s", got)
	}
}
