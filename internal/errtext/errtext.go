// Package errtext writes an error for a person who uses the app.
package errtext

import "strings"

// prefix begins the text of each of the module's own errors, for a developer who
// reads a log.
const prefix = "toolbelt: "

// Plain is err's text without prefix, wherever it stands: a person did not ask
// a library anything.
func Plain(err error) string { return strings.ReplaceAll(err.Error(), prefix, "") }
