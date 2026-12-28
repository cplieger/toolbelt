package weburl

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
)

const (
	secretURL = "https://user:pa55@dl.example:8443/MARKER/a.tgz?token=MARKER#MARKER"
	origin    = "https://dl.example:8443"
)

func TestURLValueRendersOnlySchemeAndHost(t *testing.T) {
	u := New(secretURL)
	type exported struct{ URL URL }
	type unexported struct{ url URL }
	renderings := map[string]string{
		"v":                fmt.Sprintf("%v", u),
		"s":                fmt.Sprintf("%s", u),
		"plus v":           fmt.Sprintf("%+v", u),
		"sharp v":          fmt.Sprintf("%#v", u),
		"q":                fmt.Sprintf("%q", u),
		"pointer v":        fmt.Sprintf("%v", &u),
		"exported field":   fmt.Sprintf("%+v", exported{u}),
		"exported sharp":   fmt.Sprintf("%#v", exported{u}),
		"unexported field": fmt.Sprintf("%+v", unexported{u}),
		"unexported sharp": fmt.Sprintf("%#v", unexported{u}),
		"error wrap":       fmt.Errorf("get %v: %w", u, fs.ErrNotExist).Error(),
	}
	for _, h := range []struct {
		name string
		new  func(*bytes.Buffer) slog.Handler
	}{
		{"slog text", func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) }},
		{"slog json", func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) }},
	} {
		var buf bytes.Buffer
		slog.New(h.new(&buf)).Info("fetch", "url", u, slog.Any("any", u), "nested", exported{u})
		renderings[h.name] = buf.String()
	}
	js, err := json.Marshal(exported{u})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	renderings["json field"] = string(js)

	for name, got := range renderings {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(got, "MARKER") || strings.Contains(got, "pa55") || strings.Contains(got, "user") {
				t.Errorf("rendering = %q, want no path, query, fragment or userinfo", got)
			}
		})
	}
	for _, name := range []string{"v", "s", "plus v", "q", "sharp v", "exported field", "slog text"} {
		t.Run(name+" shows the origin", func(t *testing.T) {
			if !strings.Contains(renderings[name], origin) {
				t.Errorf("rendering = %q, want it to contain %q", renderings[name], origin)
			}
		})
	}
	t.Run("raw", func(t *testing.T) {
		if got := u.Raw(); got != secretURL {
			t.Errorf("Raw() = %q, want %q", got, secretURL)
		}
	})
}

func TestURLWithoutAnOriginRendersFixedText(t *testing.T) {
	for name, raw := range map[string]string{
		"relative":      "/MARKER?token=MARKER",
		"no scheme":     "dl.example/MARKER",
		"control":       "https://dl.example\x1b[31m/MARKER",
		"unparseable":   "https://dl.example/%zzMARKER",
		"opaque scheme": "mailto:MARKER@dl.example",
	} {
		t.Run(name, func(t *testing.T) {
			u := New(raw)
			if got := u.String(); got != "[url withheld]" {
				t.Errorf("String() = %q, want %q", got, "[url withheld]")
			}
			if o, h := u.Origin(), u.Hostname(); o != "" || h != "" {
				t.Errorf("Origin() = %q, Hostname() = %q; want nothing", o, h)
			}
		})
	}
	t.Run("zero value", func(t *testing.T) {
		var u URL
		if got := u.Raw(); got != "" {
			t.Errorf("Raw() = %q, want empty", got)
		}
		if got := fmt.Sprint(u); got != noURL || New("").String() != noURL {
			t.Errorf("Sprint() = %q, want %q", got, noURL)
		}
	})
}

func TestHostname(t *testing.T) {
	for raw, want := range map[string]string{
		secretURL:                       "dl.example",
		"https://[2001:db8::1]:8443/p":  "2001:db8::1",
		"https://dl.\u202eexample/x":    "dl.%E2%80%AEexample",
		"https://dl.%C2%9B31mexample/x": "dl.%C2%9B31mexample",
	} {
		if got := New(raw).Hostname(); got != want {
			t.Errorf("New(%q).Hostname() = %q, want %q", raw, got, want)
		}
	}
}

type causeError struct{ code int }

func (e *causeError) Error() string { return fmt.Sprintf("GET %s: code %d", secretURL, e.code) }

func TestFixedKeepsTheCauseBehindItsText(t *testing.T) {
	cause := &causeError{code: 7}
	err := fmt.Errorf("install: %w", Fixed("download failed", fmt.Errorf("wrapped: %w: %w", fs.ErrNotExist, cause)))
	t.Run("text", func(t *testing.T) {
		if got, want := err.Error(), "install: download failed"; got != want {
			t.Errorf("Error() = %q, want %q", got, want)
		}
	})
	t.Run("is", func(t *testing.T) {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Error("errors.Is(err, fs.ErrNotExist) = false, want true")
		}
	})
	t.Run("as", func(t *testing.T) {
		if ce, ok := errors.AsType[*causeError](err); !ok || ce.code != 7 {
			t.Errorf("errors.AsType[*causeError] = %v, %v, want the cause", ce, ok)
		}
	})
}

// An unencoded '#', '?' or '/' in a credential ends the authority early, so
// the parsed host is a slice of the credential; such a URL renders as the
// fixed text. urlform owns the rule for the '@' that only looks like one.
func TestURLWithACutUserinfoRendersFixedText(t *testing.T) {
	for raw, want := range map[string]string{
		"http://user:12#x@host/p":                            "[url withheld]",
		"https://user:12/rest@host/a.tgz":                    "[url withheld]",
		"https://ghp_TOKEN/a/b@host/repo":                    "[url withheld]",
		"https://user:pa55@host.example/a.tgz":               "https://host.example",
		"https://user:pass@[2001:db8::1]:8443/p":             "https://[2001:db8::1]:8443",
		"https://github.com/o/r/releases/download/a@1/x.tgz": "https://github.com",
		"https://registry.npmjs.org/@scope/name":             "https://registry.npmjs.org",
		"https://proxy.golang.org/github.com/o/r/@v/list":    "https://proxy.golang.org",
	} {
		if got := New(raw).String(); got != want {
			t.Errorf("New(%q).String() = %q, want %q", raw, got, want)
		}
	}
}
