// Package errtext writes an error for a person who uses the app.
package errtext

import "strings"

// Prefix begins the text of each of the module's own errors, for a developer who
// reads a log.
const Prefix = "toolbelt: "

// Plain is err's text without Prefix, wherever it stands: a person did not ask
// a library anything.
func Plain(err error) string { return strings.ReplaceAll(err.Error(), Prefix, "") }
