package errtext

import (
	"errors"
	"fmt"
	"testing"
)

func TestPlain(t *testing.T) {
	inner := errors.New("toolbelt: tool not found")
	for want, err := range map[string]error{
		"tool not found":              inner,
		"install gh: tool not found":  fmt.Errorf("install gh: %w", inner),
		"invalid config: no folder":   errors.New("toolbelt: invalid config: toolbelt: no folder"),
		"an app's toolbelt is no tag": errors.New("an app's toolbelt is no tag"),
	} {
		if got := Plain(err); got != want {
			t.Errorf("Plain(%q) = %q, want %q", err, got, want)
		}
	}
}
