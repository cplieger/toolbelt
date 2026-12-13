// Package weburl carries a URL that renders as its scheme and host only, and
// the error that shows a fixed text in place of a cause that may quote one.
//
// A URL's path, query, fragment and userinfo can hold a credential, so every
// fmt rendering a log line or an error can reach shows the origin alone, and
// an encoder that reflects over it sees no exported field. [URL.Raw] is the
// one way to the full value, called where a request is built.
package weburl

import (
	"fmt"
	"net/url"
	"strings"
)

// invalid is what a URL with no parseable scheme and host renders as.
const invalid = "[invalid URL]"

// URL is a URL value whose every rendering is its scheme and host. The zero
// value is the empty URL.
//
// The value sits behind a pointer because fmt prints an unexported field of a
// containing struct by reflection, without calling its methods, and prints a
// nested pointer as an address.
type URL struct {
	raw *string
}

// New wraps raw.
func New(raw string) URL { return URL{raw: &raw} }

// Raw returns the full URL. Its callers build a request or derive a value
// that is never displayed.
func (u URL) Raw() string {
	if u.raw == nil {
		return ""
	}
	return *u.raw
}

// Origin returns "scheme://host", or false when the URL has no scheme and host
// that parse and are printable ASCII.
func (u URL) Origin() (string, bool) {
	p, ok := u.parse()
	if !ok {
		return "", false
	}
	return p.Scheme + "://" + p.Host, true
}

// Hostname returns the host without its port, or false as Origin does.
func (u URL) Hostname() (string, bool) {
	p, ok := u.parse()
	if !ok {
		return "", false
	}
	return p.Hostname(), true
}

func (u URL) parse() (*url.URL, bool) {
	raw := u.Raw()
	p, err := url.Parse(raw)
	if err != nil || p.Scheme == "" || p.Host == "" || !printableASCII(p.Scheme) || !printableASCII(p.Host) || cutUserinfo(raw, p) {
		return nil, false
	}
	return p, true
}

// cutUserinfo reports an '@' after the authority's end that may close a
// credential: an unencoded '/', '?' or '#' in userinfo ends the authority
// early, so the parsed host is a slice of the credential (RFC 3986 section
// 3.2). It withholds when such an '@' exists and the parse already took
// userinfo, the host has no dot and is not a bracketed IPv6 literal, or the
// '@' sits inside a segment. An '@' that opens a segment of a dotted host, as
// in npm's /@scope/name or the module proxy's /@v/, is a path.
func cutUserinfo(raw string, p *url.URL) bool {
	_, rest, _ := strings.Cut(raw, "//")
	end := strings.IndexAny(rest, "/?#")
	if end < 0 || !strings.Contains(rest[end:], "@") {
		return false
	}
	if p.User != nil || !strings.Contains(p.Hostname(), ".") && !strings.HasPrefix(p.Host, "[") {
		return true
	}
	for seg := range strings.SplitSeq(rest[end+1:], "/") {
		seg, _, _ = strings.Cut(seg, "?")
		seg, _, _ = strings.Cut(seg, "#")
		if strings.Index(seg, "@") > 0 {
			return true
		}
	}
	return false
}

func printableASCII(s string) bool {
	for i := range len(s) {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// String returns the origin, or "[invalid URL]".
func (u URL) String() string {
	if o, ok := u.Origin(); ok {
		return o
	}
	return invalid
}

// GoString returns the origin as a Go-syntax string.
func (u URL) GoString() string { return fmt.Sprintf("weburl.URL(%q)", u.String()) }

// Format applies the verb and its flags to the origin, %#v through GoString.
func (u URL) Format(f fmt.State, verb rune) {
	if verb == 'v' && f.Flag('#') {
		_, _ = fmt.Fprint(f, u.GoString())
		return
	}
	_, _ = fmt.Fprintf(f, fmt.FormatString(f, verb), u.String())
}

// Error renders a fixed message while errors.Is and errors.As still reach
// its cause, so a caller can match a status, a refusal or a rate limit the
// text leaves out.
type Error struct {
	err error
	msg string
}

// Fixed returns an error whose text is msg and whose cause is err.
func Fixed(msg string, err error) error { return &Error{err: err, msg: msg} }

func (e *Error) Error() string { return e.msg }
func (e *Error) Unwrap() error { return e.err }
