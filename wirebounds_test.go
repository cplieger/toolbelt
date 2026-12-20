package toolbelt

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/cplieger/go/jsonx/v2"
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
	b, err := json.Marshal(GitHubRateLimit{ResetAt: 1765700000000, Limit: 60})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"reset_at":1765700000000,"limit":60,"authenticated":false}`; string(b) != want {
		t.Errorf("GitHubRateLimit JSON = %s, want %s", b, want)
	}
}

// TestRateLimitFrom_HeadersPastTheWireRangeReadAsAbsent pins that a GitHub
// header whose value the wire types cannot carry is dropped as a malformed one
// is, so the refusal's wire form stays inside each field's Range.
func TestRateLimitFrom_HeadersPastTheWireRangeReadAsAbsent(t *testing.T) {
	now := time.Unix(1_765_700_000, 0)
	tooFar := strconv.FormatInt(jsonx.MaxSafeInteger/1000+1, 10)
	resp := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{
		"X-Ratelimit-Limit":     {strconv.FormatInt(jsonx.MaxSafeInteger+1, 10)},
		"X-Ratelimit-Remaining": {"0"},
		"X-Ratelimit-Reset":     {tooFar},
		"Retry-After":           {tooFar},
	}, Body: http.NoBody}
	rl := rateLimitFrom(resp, false, now)
	if rl == nil {
		t.Fatal("rateLimitFrom = nil, want a limit: remaining 0 is the primary quota")
	}
	if w := rl.Wire(); w.Limit != 0 || w.ResetAt != 0 {
		t.Errorf("wire = %+v, want limit and reset_at absent, as for a primary limit naming no time", w)
	}
}
