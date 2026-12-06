//go:build linux

package pin

import (
	"strings"
	"testing"
)

// TestRefusedScalarsAreNotEchoed keeps a refused uid out of the error, which
// names the index and the grammar.
func TestRefusedScalarsAreNotEchoed(t *testing.T) {
	t.Run("trusted uid", func(t *testing.T) {
		c := newFakeEnv(t).config()
		c.TrustedUIDs = []int{0, -98765}
		_, err := New(c)
		if err == nil || strings.Contains(err.Error(), "98765") || !strings.Contains(err.Error(), "TrustedUIDs[1]") {
			t.Errorf("New = %v, want TrustedUIDs[1] refused without its value", err)
		}
	})
}
