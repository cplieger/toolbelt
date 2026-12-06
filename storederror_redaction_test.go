package toolbelt

import (
	"strings"
	"testing"
)

// TestStoredFailureTailCarriesNoControlByte pins rule 2 for the installer's
// own output: the failure tail kept in the job error, the stored status row and
// the inventory row passes textsafe, so a control byte the installer printed
// never reaches them, while the tail's text stays for the operator.
func TestStoredFailureTailCarriesNoControlByte(t *testing.T) {
	cases := []struct {
		name, install, keep string
	}{
		{
			name:    "a failing install script",
			install: `printf 'step \033[31mone\033[0m\nfatal: \033]0;title\007boom\n'; exit 3`,
			keep:    "boom",
		},
		{
			name: "a probe the loader refused",
			install: `printf '#!/bin/sh\nprintf "broken: \\033[31mlibfake.so.1\\033[0m\\n" >&2\nexit 127\n' > "$BIN/broken" && ` +
				`chmod 755 "$BIN/broken"`,
			keep: "libfake.so.1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			job, err := e.Add(t.Context(), &AddRequest{
				Name: "broken", Source: SourceManual, Version: "1.0.0", Install: tc.install,
			})
			if err != nil {
				t.Fatal(err)
			}
			final := waitJob(t, e, job.ID)
			if final.State != JobFailed {
				t.Fatalf("job state = %s, want failed (tail %v)", final.State, final.OutputTail)
			}
			inv, err := e.Inventory()
			if err != nil {
				t.Fatal(err)
			}
			texts := map[string]string{
				"job error":    final.Error,
				"stored error": mustState(t, e.store).Tools["broken"].LastError,
				"inventory":    inv.Tools[0].LastError,
			}
			for where, text := range texts {
				if strings.ContainsAny(text, "\x1b\x07\n") {
					t.Errorf("%s = %q, want no control byte", where, text)
				}
				if !strings.Contains(text, tc.keep) {
					t.Errorf("%s = %q, want the installer's text %q kept", where, text, tc.keep)
				}
			}
		})
	}
}
