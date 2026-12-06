package toolbelt

import (
	"strings"

	"golang.org/x/mod/module"
)

// The package-manager ref grammars validateSource applies. Each ref reaches
// a package manager's argv and a registry URL, so a ref that would read as
// an option (a leading '-') or carry a URL's query or userinfo is refused.

// validNpmRef reports whether ref is a name validate-npm-package-name accepts
// for an existing package (validForOldPackages,
// https://github.com/npm/validate-npm-package-name/blob/main/lib/index.js):
// URL-safe as a whole or as `@scope/name`, no leading '.', '-' or '_' on the
// whole name, no leading '.' on a scoped name, and not node_modules or
// favicon.ico. It also keeps the 214-character limit package.json states
// (https://docs.npmjs.com/cli/v11/configuring-npm/package-json#name).
func validNpmRef(ref string) bool {
	if ref == "" || len(ref) > 214 || strings.ContainsRune(".-_", rune(ref[0])) {
		return false
	}
	if lower := strings.ToLower(ref); lower == "node_modules" || lower == "favicon.ico" {
		return false
	}
	if npmURLSafe(ref) {
		return true
	}
	scope, name, ok := strings.Cut(ref, "/")
	scope, scoped := strings.CutPrefix(scope, "@")
	return ok && scoped && scope != "" && name != "" && name[0] != '.' &&
		npmURLSafe(scope) && npmURLSafe(name)
}

// npmURLSafe reports whether encodeURIComponent leaves s unchanged.
func npmURLSafe(s string) bool {
	for _, r := range s {
		if !isASCIIAlnum(r) && !strings.ContainsRune("-_.!~*'()", r) {
			return false
		}
	}
	return true
}

// validPipRef reports whether ref is a PEP 508 distribution name
// (https://packaging.python.org/en/latest/specifications/name-normalization/).
func validPipRef(ref string) bool {
	if ref == "" || !isASCIIAlnum(rune(ref[0])) || !isASCIIAlnum(rune(ref[len(ref)-1])) {
		return false
	}
	for _, r := range ref {
		if !isASCIIAlnum(r) && !strings.ContainsRune("._-", r) {
			return false
		}
	}
	return true
}

// validCargoRef reports whether ref is a crates.io crate name: a letter, then
// letters, digits, '-' or '_', at most 64 characters
// (https://doc.rust-lang.org/cargo/reference/manifest.html#the-name-field).
func validCargoRef(ref string) bool {
	if ref == "" || len(ref) > 64 {
		return false
	}
	if r := rune(ref[0]); (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
		return false
	}
	for _, r := range ref {
		if !isASCIIAlnum(r) && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// validGoRef reports whether ref is a package path `go install` resolves
// through the module proxy: a valid import path whose first element passes
// module.CheckPath, which holds a module host to lowercase letters, digits,
// '.' and '-' with a dot and no leading '-' or '.'.
func validGoRef(ref string) bool {
	host, _, _ := strings.Cut(ref, "/")
	return module.CheckImportPath(ref) == nil && module.CheckPath(host) == nil
}

// validRepoRef reports whether ref is minParts or more slash-separated
// owner/repo components of letters, digits, '.', '-' or '_', none of them
// "." or "..", and none starting with '-'.
func validRepoRef(ref string, minParts int) bool {
	parts := strings.Split(ref, "/")
	if len(parts) < minParts {
		return false
	}
	for _, p := range parts {
		if !validRepoPart(p) {
			return false
		}
	}
	return true
}

func validRepoPart(p string) bool {
	if p == "" || p == "." || p == ".." || p[0] == '-' {
		return false
	}
	for _, r := range p {
		if !isASCIIAlnum(r) && !strings.ContainsRune("._-", r) {
			return false
		}
	}
	return true
}

func isASCIIAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}
