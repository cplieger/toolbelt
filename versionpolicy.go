package toolbelt

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// A version's alphabet belongs to the SOURCE that produced it; the path
// constraint this engine adds is a separate axis. One alphabet over every
// source fused the two and refused openssh-client's legal Debian version
// 1:10.0p1-7+deb13u4 for carrying a colon a forge tag may not carry.

// versionGrammar is the alphabet one source's producer can legally emit.
type versionGrammar int

const (
	// The zero value names no alphabet, so a source kind missing from
	// sourceVersionGrammar cannot inherit one.
	_ versionGrammar = iota
	// grammarTag is a forge tag or registry semver — the narrowest,
	// because only these sources put the version in a path component, a
	// URL segment and a bash $VERSION.
	grammarTag
	// grammarAquaTag is an aqua package's release tag: grammarTag plus '@'
	// and '/'-separated segments, as monorepos tag a package
	// (kustomize/v5.8.3, @biomejs/biome@2.6.10). It reaches a URL, where no
	// segment starting with '.' can be read as "." or "..", and a path
	// component only through versionDirName.
	grammarAquaTag
	// grammarDebian is Debian Policy 5.6.12. A pinned version reaches
	// apt-get as one operand, pkg=version after --; the leading
	// alphanumeric and the absence of space and '=' keep it from reading
	// as an option or splitting.
	grammarDebian
	// grammarPEP440 is PyPI's alphabet, '!' epoch separator included. A
	// pip version reaches uv's argv and no path.
	grammarPEP440
)

// maxVersionLen bounds every grammar. The value lands in a manifest, a
// state file and (under grammarTag and grammarAquaTag) a path component.
const maxVersionLen = 100

// sourceVersionGrammar maps each source kind to its producer's grammar.
// TestSourceVersionGrammarIsTotal fails when a source constant is added
// without an entry, because the alternative is the zero grammar reaching
// a caller that then has to guess.
var sourceVersionGrammar = map[string]versionGrammar{
	SourceAqua:    grammarAquaTag,
	SourceRelease: grammarTag,
	SourceNpm:     grammarTag,
	SourceCargo:   grammarTag,
	SourceGo:      grammarTag,
	SourceManual:  grammarTag,
	SourceApt:     grammarDebian,
	SourcePip:     grammarPEP440,
}

// versionPatterns holds one anchored pattern per grammar. Every pattern
// requires a leading alphanumeric, which is what makes ".." and a
// leading "-" unrepresentable: the first would escape the versioned
// install directory and the second would reach a package manager's argv
// as an option.
var versionPatterns = map[versionGrammar]*regexp.Regexp{
	grammarTag:     regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`),
	grammarAquaTag: regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9._+@-]*(?:/[A-Za-z0-9_+@-][A-Za-z0-9._+@-]*)*$`),
	// Two alternatives, not one class: Debian admits a ':' only when an
	// epoch introduces it.
	grammarDebian: regexp.MustCompile(`^(?:[0-9]+:[A-Za-z0-9][A-Za-z0-9.+~:-]*|[A-Za-z0-9][A-Za-z0-9.+~-]*)$`),
	grammarPEP440: regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+!-]*$`),
}

// sourceKind is the part of a source string before its ':' — "apt" for
// "apt:openssh-client", and the whole string for SourceManual, which
// carries no ref.
func sourceKind(source string) string {
	kind, _, _ := strings.Cut(source, ":")
	return kind
}

// validVersion reports whether v is a legal version for the source that
// produced it.
//
// An empty or unrecognised source names no grammar, so the union of all
// three applies. Such a row cannot install (resolveInstallTarget refuses
// a source-less entry) and Patch cannot set its source, so the version
// stays inert; refusing a legal Debian version on a not-yet-hydrated apt
// template would be this function's own defect one door over.
func validVersion(source, v string) bool {
	if v == "" || len(v) > maxVersionLen {
		return false
	}
	if g, ok := sourceVersionGrammar[sourceKind(source)]; ok {
		return versionPatterns[g].MatchString(v)
	}
	for _, re := range versionPatterns {
		if re.MatchString(v) {
			return true
		}
	}
	return false
}

// versionRejected explains a refused version by naming the grammar it
// failed, so a Debian epoch and a shell injection do not share one
// message. It never quotes the version: a refused value is not proven to
// be one, and a misplaced credential must not reach job output.
func versionRejected(source string) error {
	g, ok := sourceVersionGrammar[sourceKind(source)]
	if !ok {
		return errors.New("version is not a legal version string")
	}
	switch g {
	case grammarDebian:
		return errors.New("version is not a Debian version ([epoch:]upstream[-revision])")
	case grammarPEP440:
		return errors.New("version is not a PEP 440 version")
	case grammarAquaTag:
		return errors.New("version is not a release tag, which allows only letters, digits, '.', '-', '_', '+', '@' and '/' between segments")
	default:
		return errors.New("version is not a release tag, which allows only letters, digits, '.', '-', '_' and '+'")
	}
}

// pythonRequestPattern admits only uv's version-number request form
// (3, 3.14, 3.14.2): uv also takes paths and executable names
// (https://docs.astral.sh/uv/concepts/python-versions/#requesting-a-version),
// which would build a venv on an interpreter outside the managed dir.
var pythonRequestPattern = regexp.MustCompile(`^\d{1,4}(\.\d{1,4}){0,2}$`)

// validatePython refuses a Tool.Python request that is not a bare version, or
// one on a source other than pip:. An empty source is a template the catalog
// hydrates later, so only the grammar applies until then. Neither error
// quotes the refused value; the source is named only by a known kind.
func validatePython(source, python string) error {
	if python == "" {
		return nil
	}
	if !pythonRequestPattern.MatchString(python) {
		return errors.New("python is not a version such as 3.14")
	}
	kind := sourceKind(source)
	if kind == "" || kind == SourcePip {
		return nil
	}
	if _, known := sourceVersionGrammar[kind]; known {
		return fmt.Errorf("python applies only to pip: sources, not %s: sources", kind)
	}
	return errors.New("python applies only to pip: sources")
}

// validateAllowScripts refuses Tool.AllowScripts on a source other than npm:,
// where it would say something the install does not do. An empty source is a
// template the catalog hydrates later.
func validateAllowScripts(t *Tool) error {
	if kind := sourceKind(t.Source); t.AllowScripts && kind != "" && kind != SourceNpm {
		return errors.New("allow_scripts applies only to npm: sources")
	}
	return nil
}

// validatePrereleases refuses Tool.Prereleases on a source whose versions the
// engine does not choose: Debian picks an apt: tool's, and nobody a manual one's.
func validatePrereleases(t *Tool) error {
	if kind := sourceKind(t.Source); t.Prereleases != nil && *t.Prereleases && (kind == SourceApt || kind == SourceManual) {
		return errors.New("prereleases does not apply to apt: and manual sources")
	}
	return nil
}

// validateArgs refuses an element of the field name that execve(2) cannot
// pass: arguments are NUL-terminated, so the command could never run.
func validateArgs(name string, args []string) error {
	for i, a := range args {
		if strings.ContainsRune(a, 0) {
			return fmt.Errorf("%s[%d] contains a NUL byte", name, i)
		}
	}
	return nil
}
