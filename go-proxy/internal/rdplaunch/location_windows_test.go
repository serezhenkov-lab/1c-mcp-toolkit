package rdplaunch

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocationMatchesS18(t *testing.T) {
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.VolumeName(t.TempDir()) + "\\Test\\База"
	for _, tc := range []struct {
		reg  registration
		json string
	}{
		{registration{server: "LAB", ref: "Sample"}, "[\"v1\",\"server\",\"lab\",1541,\"sample\"]"},
		{registration{server: "LAB:2541", ref: "Тест"}, "[\"v1\",\"server\",\"lab\",2541,\"тест\"]"},
		{registration{path: dir}, fmt.Sprintf("[\"v1\",\"local\",%q,%q]", strings.ToLower(host), strings.ToLower(dir))},
		{registration{server: "lab:0", ref: "Test"}, ""},
		{registration{}, ""},
	} {
		want := ""
		if tc.json != "" {
			want = fmt.Sprintf("%x", sha256.Sum256([]byte(tc.json)))
		}
		if tc.reg.location() != want {
			t.Error("unexpected address fingerprint", tc.reg.server)
		}
	}
}
