package rdplaunch

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestBundledToolkit(t *testing.T) {
	dir := t.TempDir()
	a := bundledToolkit(filepath.Join(dir, "toolkit-agent.exe"))
	if filepath.Dir(a.Path) != dir || !regexp.MustCompile(`^Toolkit-[A-Z][0-9]{2}\.epf$`).MatchString(filepath.Base(a.Path)) ||
		!regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a.SHA256) {
		t.Fatal("wrong bundle")
	}
	var f heldFiles
	defer f.close()
	if f.verify(a) {
		t.Fatal("missing")
	}
	if os.WriteFile(a.Path, []byte("untrusted"), 0600) != nil || f.verify(a) {
		t.Fatal("untrusted")
	}
	if source := os.Getenv("TOOLKIT_STANDARD_FIXTURE"); source != "" {
		// A release fixture is read only when explicitly supplied.
		a.Path = source
		if !f.verify(a) {
			t.Fatal("Standard EPF hash mismatch")
		}
	}
	if source := os.Getenv("TOOLKIT_S18_FIXTURE"); source != "" {
		const s18 = "92ee56c69d072fd32fa027bce7c85161452b67ddd136550f76e0c5ffc6ac7a9d"
		if !f.verify(Artifact{Path: source, SHA256: s18}) {
			t.Fatal("S18 hash mismatch")
		}
		a.Path = source
		if f.verify(a) != (a.SHA256 == s18) {
			t.Fatal("wrong release accepted")
		}
	}
}
