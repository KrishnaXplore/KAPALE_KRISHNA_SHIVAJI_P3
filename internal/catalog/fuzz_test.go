package catalog

import (
	"os"
	"path/filepath"
	"testing"
)

// FuzzDecode: Decode never panics, and an accepted catalog's canonical
// form decodes to the same checksum.
func FuzzDecode(f *testing.F) {
	files, _ := filepath.Glob(filepath.Join(fixtures, "*", "*.json"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil {
			f.Add(b)
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		c, err := Decode(data)
		if err != nil {
			return
		}
		again, err := Decode(c.Canonical())
		if err != nil {
			t.Fatalf("canonical form rejected: %v\n%s", err, c.Canonical())
		}
		if again.Checksum() != c.Checksum() {
			t.Fatalf("checksum not stable:\n%s\n%s", c.Canonical(), again.Canonical())
		}
	})
}
