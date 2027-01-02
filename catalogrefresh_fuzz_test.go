package toolbelt

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

// An address that passes is one the engine's client can ask, and a refusal gives away
// nothing of what may be a secret in it.
func FuzzCheckCatalogURL(f *testing.F) {
	for _, seed := range []string{
		DefaultCatalogURL, "https://example.com:443/c.json", "https://example.com:8443/", "http://example.com/", "https://192.168.1.4/",
		"https://user:sentinel-0123456789@example.com/?key=sentinel-0123456789", "https://localhost/", "https://[::1]/", "https://[2606:4700::1111]/",
		"https:example.com", "//example.com/", "https://exa mple.com/%zz", "https://example.com:/", "HTTPS://EXAMPLE.COM/", "\x00", "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		err := CheckCatalogURL(raw)
		if err == nil {
			u, perr := url.Parse(raw)
			if perr != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() != "" && u.Port() != "443" {
				t.Errorf("CheckCatalogURL(%q) = nil for %v, %v", raw, u, perr)
			}
			return
		}
		if !errors.Is(err, ErrConfig) {
			t.Errorf("CheckCatalogURL(%q) = %v, want ErrConfig", raw, err)
		}
		if u, perr := url.Parse(raw); perr == nil && u.User != nil {
			if p, _ := u.User.Password(); len(p) > 12 && strings.Contains(err.Error(), p) {
				t.Errorf("the refusal shows the password: %v", err)
			}
		}
		if u := new(url.Error); errors.As(err, &u) {
			t.Errorf("the refusal carries the whole address: %v", u)
		}
	})
}
