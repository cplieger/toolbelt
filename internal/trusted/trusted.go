// Package trusted words filesafe's custody refusals for toolbelt, whose
// Config.TrustedUIDs and pin.Config.TrustedUIDs are filesafe's Trust.UIDs.
package trusted

import (
	"errors"
	"fmt"

	"github.com/cplieger/go/filesafe"
)

// Refusal is lead followed by err, a refusal from t.CheckCustody or
// t.CheckCustodyEntry. filesafe ends a refusal that names a user, while t
// declares none, with its hint to declare that user as trusted; Refusal then
// names the setting, so the text ends "declare the user as trusted in
// TrustedUIDs". errors.Is and errors.As still reach err.
func Refusal(lead string, err error, t filesafe.Trust) error {
	if ce, ok := errors.AsType[*filesafe.CustodyError](err); ok && len(t.UIDs) == 0 && ce.Principal == filesafe.PrincipalNamedUser {
		return fmt.Errorf("%s: %w in TrustedUIDs", lead, err)
	}
	return fmt.Errorf("%s: %w", lead, err)
}
