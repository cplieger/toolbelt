package toolbelt

import (
	"encoding/json"
	"testing"
)

// TestWireIntegerRanges pins the range a generated JavaScript client reads
// from each bounded wire type: 0 to Number.MAX_SAFE_INTEGER.
func TestWireIntegerRanges(t *testing.T) {
	const maxSafe = 9007199254740991
	for name, r := range map[string]func() (int64, int64){
		"UnixMillis": UnixMillis(0).Range,
		"Count":      Count(0).Range,
	} {
		if lo, hi := r(); lo != 0 || hi != maxSafe {
			t.Errorf("%s.Range() = %d, %d; want 0, %d", name, lo, hi, maxSafe)
		}
	}
}

// TestWireIntegersEncodeAsNumbers pins that the bounded types leave the JSON a
// plain number, as the int64 and int fields they replaced wrote it.
func TestWireIntegersEncodeAsNumbers(t *testing.T) {
	b, err := json.Marshal(ForgeRateLimit{Family: "github", ResetAt: 1765700000000})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"family":"github","reset_at":1765700000000,"authenticated":false}`; string(b) != want {
		t.Errorf("ForgeRateLimit JSON = %s, want %s", b, want)
	}
}
