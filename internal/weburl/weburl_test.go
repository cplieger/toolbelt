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
	text, err := u.MarshalText()
	if err != nil {
		t.Fatalf("MarshalText() error = %v", err)
	}
	renderings["MarshalText"] = string(text)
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
	for _, name := range []string{"v", "s", "plus v", "q", "sharp v", "exported field", "slog text", "slog json", "MarshalText", "json field"} {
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
		"empty":         "",
		"relative":      "/MARKER?token=MARKER",
		"no scheme":     "dl.example/MARKER",
		"control":       "https://dl.example\x1b[31m/MARKER",
		"unparseable":   "https://dl.example/%zzMARKER",
		"bidi host":     "https://dl.\u202eexample/MARKER",
		"opaque scheme": "mailto:MARKER@dl.example",
	} {
		t.Run(name, func(t *testing.T) {
			u := New(raw)
			if got := u.String(); got != invalid {
				t.Errorf("String() = %q, want %q", got, invalid)
			}
			if _, ok := u.Origin(); ok {
				t.Error("Origin() ok = true, want false")
			}
			if _, ok := u.Hostname(); ok {
				t.Error("Hostname() ok = true, want false")
			}
		})
	}
	t.Run("zero value", func(t *testing.T) {
		var u URL
		if got := u.Raw(); got != "" {
			t.Errorf("Raw() = %q, want empty", got)
		}
		if got := fmt.Sprint(u); got != invalid {
			t.Errorf("Sprint() = %q, want %q", got, invalid)
		}
	})
}

func TestHostnameDropsThePort(t *testing.T) {
	got, ok := New(secretURL).Hostname()
	if !ok || got != "dl.example" {
		t.Errorf("Hostname() = %q, %v, want %q, true", got, ok, "dl.example")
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
