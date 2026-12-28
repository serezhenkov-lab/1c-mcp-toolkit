package v8select

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Harness owns select.go. Keep the proxy build independent of other checkouts.
func TestHarnessSource(t *testing.T) {
	skills := os.Getenv("TOOLKIT_HARNESS_SKILLS")
	if skills == "" {
		t.Skip("set TOOLKIT_HARNESS_SKILLS to compare with 1c-harness")
	}
	root := filepath.Clean(filepath.Join(skills, "../../../../.."))
	read := func(name string) []byte {
		b, e := os.ReadFile(name)
		if e != nil {
			t.Fatal(e)
		}
		return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	}
	if !bytes.Equal(read("select.go"), read(filepath.Join(root, "integrations/skills/cc1c-codex/v8select/select.go"))) {
		t.Fatal("refresh the vendored Harness selector")
	}
}
