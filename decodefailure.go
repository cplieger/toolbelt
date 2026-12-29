package toolbelt

import (
	"errors"
	"strings"
	"time"

	"github.com/cplieger/go/core/jsonx"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// jsonDecodeError renders a failure of jsonx.Unmarshal without a byte of the
// document, keeping the decoder's error for errors.Is and errors.As. A value in
// an operator's file can be a secret, and a map key, such as a tool name, has
// not been validated when the decode fails, so the text is *jsonx.Error's: the
// kind, the byte offset and the field path, a map key as [*].
func jsonDecodeError(err error) error {
	return weburl.Fixed(decodeFailureText(err), err)
}

func decodeFailureText(err error) string {
	refused, ok := errors.AsType[*jsonx.Error](err)
	if !ok {
		return "does not decode"
	}
	if _, ok := errors.AsType[*time.ParseError](refused); ok {
		// "wrong type" would send a person looking for quotes.
		msg := "a timestamp is not RFC 3339"
		if path := refused.Path(nil); path != "" {
			msg += " in " + path
		}
		return msg
	}
	return strings.TrimPrefix(refused.Error(), "jsonx: ")
}
