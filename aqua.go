package toolbelt

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"text/template"
	"unicode"

	"github.com/cplieger/go/textsafe"
	"github.com/cplieger/toolbelt/v3/internal/unpack"
	"github.com/expr-lang/expr"
	goversion "github.com/hashicorp/go-version"
)

// Aqua registry type string literals shared across the package.
const (
	aquaTypeGitHubRelease = "github_release"
	aquaTypeHTTP          = "http"
	aquaTypeGitHubContent = "github_content"
	aquaTypeGitHubArchive = "github_archive"
)

// goosLinux is the one GOOS the engine resolves definitions for.
const goosLinux = "linux"

// AquaPackage is the subset of an aqua-registry package definition the
// engine evaluates. Field names mirror the upstream YAML/JSON schema
// (https://aquaproj.github.io/docs/reference/registry-config), which the
// catalog compiler (cmd/toolcatalog) relies on to unmarshal registry
// files directly. Windows- and
// darwin-only concerns (rosetta2, windows_arm_emulation,
// complete_windows_ext) are intentionally absent: the engine resolves
// for linux only, and the evaluator resolves everything for linux/GOARCH.
type AquaPackage struct {
	Replacements     map[string]string     `json:"replacements,omitempty" yaml:"replacements"`
	Checksum         *AquaChecksum         `json:"checksum,omitempty" yaml:"checksum"`
	VersionConstr    string                `json:"version_constraint,omitempty" yaml:"version_constraint"`
	VersionSource    string                `json:"version_source,omitempty" yaml:"version_source"`
	Asset            string                `json:"asset,omitempty" yaml:"asset"`
	URL              string                `json:"url,omitempty" yaml:"url"`
	Path             string                `json:"path,omitempty" yaml:"path"`
	Crate            string                `json:"crate,omitempty" yaml:"crate"`
	Name             string                `json:"name,omitempty" yaml:"name"`
	Format           string                `json:"format,omitempty" yaml:"format"`
	RepoOwner        string                `json:"repo_owner,omitempty" yaml:"repo_owner"`
	RepoName         string                `json:"repo_name,omitempty" yaml:"repo_name"`
	VersionPrefix    string                `json:"version_prefix,omitempty" yaml:"version_prefix"`
	Description      string                `json:"description,omitempty" yaml:"description"`
	Type             string                `json:"type" yaml:"type"`
	VersionFilter    string                `json:"version_filter,omitempty" yaml:"version_filter"`
	VersionOverrides []AquaVersionOverride `json:"version_overrides,omitempty" yaml:"version_overrides"`
	SupportedEnvs    []string              `json:"supported_envs,omitempty" yaml:"supported_envs"`
	Overrides        []AquaOverride        `json:"overrides,omitempty" yaml:"overrides"`
	Files            []AquaFile            `json:"files,omitempty" yaml:"files"`
	NoAsset          bool                  `json:"no_asset,omitempty" yaml:"no_asset"`
}

// AquaFile names one binary inside the extracted artifact.
type AquaFile struct {
	Name string `json:"name" yaml:"name"`
	Src  string `json:"src,omitempty" yaml:"src"` // template; default = Name
}

// AquaOverride adjusts fields for the platforms it matches: GOOS, GOARCH,
// Envs (supported_envs entries; a present empty list matches nothing, and
// omitzero keeps it through the catalog's JSON) and Variants.
type AquaOverride struct {
	Replacements map[string]string `json:"replacements,omitempty" yaml:"replacements"`
	Checksum     *AquaChecksum     `json:"checksum,omitempty" yaml:"checksum"`
	Type         string            `json:"type,omitempty" yaml:"type"`
	GOOS         string            `json:"goos,omitempty" yaml:"goos"`
	GOArch       string            `json:"goarch,omitempty" yaml:"goarch"`
	Asset        string            `json:"asset,omitempty" yaml:"asset"`
	URL          string            `json:"url,omitempty" yaml:"url"`
	Format       string            `json:"format,omitempty" yaml:"format"`
	Files        []AquaFile        `json:"files,omitempty" yaml:"files"`
	Envs         []string          `json:"envs,omitzero" yaml:"envs"`
	Variants     []AquaVariant     `json:"variants,omitempty" yaml:"variants"`
}

// AquaVariant is a host condition an override matches on besides the
// platform. aqua knows the key "libc" only, valued "glibc" or "musl"; an
// override naming another key never matches.
type AquaVariant struct {
	Key   string `json:"key" yaml:"key"`
	Value string `json:"value" yaml:"value"`
}

// AquaVersionOverride switches definition fields per version range. A
// nil pointer field means "inherit from the package root". ErrorMessage
// fences the range off: upstream's text for why its versions must not be
// installed. aqua reads it only here: its package root field is yaml:"-"
// (https://aquaproj.github.io/docs/reference/registry-config/error_message,
// pkg/config/registry/package_info.go in aquaproj/aqua).
type AquaVersionOverride struct {
	Asset         *string            `json:"asset,omitempty" yaml:"asset"`
	URL           *string            `json:"url,omitempty" yaml:"url"`
	Format        *string            `json:"format,omitempty" yaml:"format"`
	Replacements  *map[string]string `json:"replacements,omitempty" yaml:"replacements"`
	Checksum      *AquaChecksum      `json:"checksum,omitempty" yaml:"checksum"`
	NoAsset       *bool              `json:"no_asset,omitempty" yaml:"no_asset"`
	VersionPrefix *string            `json:"version_prefix,omitempty" yaml:"version_prefix"`
	ErrorMessage  *string            `json:"error_message,omitempty" yaml:"error_message"`
	VersionConstr string             `json:"version_constraint,omitempty" yaml:"version_constraint"`
	Type          string             `json:"type,omitempty" yaml:"type"`
	RepoOwner     string             `json:"repo_owner,omitempty" yaml:"repo_owner"`
	RepoName      string             `json:"repo_name,omitempty" yaml:"repo_name"`
	Files         []AquaFile         `json:"files,omitempty" yaml:"files"`
	Overrides     []AquaOverride     `json:"overrides,omitempty" yaml:"overrides"`
	SupportedEnvs []string           `json:"supported_envs,omitempty" yaml:"supported_envs"`
}

// AquaChecksum describes where the artifact's checksum lives.
type AquaChecksum struct {
	// Replacements, when set, merge over the package's for the checksum
	// templates; an empty map renders them with none
	// (PackageInfo.GetChecksumReplacements in aquaproj/aqua).
	Replacements map[string]string    `json:"replacements,omitzero" yaml:"replacements"`
	Enabled      *bool                `json:"enabled,omitempty" yaml:"enabled"`
	Pattern      *AquaChecksumPattern `json:"pattern,omitempty" yaml:"pattern"`
	Type         string               `json:"type,omitempty" yaml:"type"` // github_release | http
	Asset        string               `json:"asset,omitempty" yaml:"asset"`
	URL          string               `json:"url,omitempty" yaml:"url"`
	Algorithm    string               `json:"algorithm,omitempty" yaml:"algorithm"` // a checksumAlgs name
	// FileFormat is how the checksum file is read: "raw" (the whole body is
	// the digest), "regexp" (Pattern), or empty for a checksum list.
	FileFormat string `json:"file_format,omitempty" yaml:"file_format"`
}

// AquaChecksumPattern holds the regular expressions a "regexp" checksum file
// is read with; each one's first capture group is the extracted value.
// Without File, the first line Checksum matches holds the digest.
type AquaChecksumPattern struct {
	Checksum string `json:"checksum" yaml:"checksum"`
	File     string `json:"file,omitempty" yaml:"file"`
}

const (
	checksumFormatRaw    = "raw"
	checksumFormatRegexp = "regexp"
)

// InstallSpec is the fully resolved plan for downloading one tool
// version on this machine: a URL, an archive format, the binaries to
// link, and an optional checksum source.
type InstallSpec struct {
	URL string
	// Format is the canonical aqua format name (tar.gz, zip, gz, raw, ...):
	// the definition's own when it declares one, a short spelling such as
	// tgz mapped onto its long name (canonicalFormat), else read off the
	// asset name's extension (unpack.FormatOf). Never empty.
	Format      string
	ChecksumURL string // empty = nothing to fetch; see ChecksumDeclared
	ChecksumAlg string
	// ChecksumFileFormat and ChecksumPattern say how the checksum file is
	// read, as AquaChecksum's FileFormat and Pattern do.
	ChecksumFileFormat string
	ChecksumPattern    AquaChecksumPattern
	Files              []AquaFile
	// fromURL[i] marks Files[i].Src as rendered from the artifact's file
	// name, which is the artifact URL's last path segment.
	fromURL []bool
	// SearchFiles marks the Files paths as GUESSES: when one is missing,
	// the install dir is searched for a same-named file instead of
	// failing. Only the release source sets it — an aqua definition is
	// authored against the artifact, so a missing declared path there is
	// a registry bug that searching would bury; a release publishes no
	// content manifest at all, so nothing was authored to search against.
	SearchFiles bool
	// ChecksumDeclared records that the definition DECLARES checksum
	// verification for this version (a checksum block that upstream did
	// not disable). It travels separately from ChecksumURL so the
	// install path can tell "this artifact is not meant to be verified"
	// from "verification was declared and we failed to obtain it" — the
	// second must refuse the install, never install unverified.
	ChecksumDeclared bool
}

// fileFromURL reports whether Files[i].Src was rendered from the artifact
// URL.
func (s *InstallSpec) fileFromURL(i int) bool { return i < len(s.fromURL) && s.fromURL[i] }

// templateVars is the variable set aqua templates reference. OS and Arch
// pass through the replacements; GOOS and GOARCH do not.
type templateVars struct {
	Version string
	SemVer  string
	OS      string
	Arch    string
	GOOS    string
	GOARCH  string
	Format  string
	// FileName is the files[] entry's name, set only for its src.
	FileName string
	// Asset is the artifact filename; AssetWithoutExt strips its archive
	// extension (used by files[].src on archives whose top directory
	// matches the asset name, e.g. astral-sh/uv).
	Asset           string
	AssetWithoutExt string
}

// aquaTemplateFuncs mirrors the sprig helpers aqua provides
// (pkg/template/template.go in aquaproj/aqua) that the standard registry
// calls, plus aqua's own trimV.
var aquaTemplateFuncs = template.FuncMap{
	"semver":    templateSemver,
	"splitList": func(sep, s string) []string { return strings.Split(s, sep) },
	"regexFind": func(pattern, s string) (string, error) {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return "", err
		}
		return re.FindString(s), nil
	},
	"trimV": func(s string) string { return strings.TrimPrefix(s, "v") },
	// sprig argument order: trimPrefix PREFIX STR / trimSuffix SUFFIX STR.
	"trimPrefix": func(prefix, s string) string { return strings.TrimPrefix(s, prefix) },
	"trimSuffix": func(suffix, s string) string { return strings.TrimSuffix(s, suffix) },
	"title":      titleCase,
	"toLower":    strings.ToLower,
	"toUpper":    strings.ToUpper,
	// sprig argument order: replace OLD NEW SRC.
	"replace": func(old, newStr, src string) string { return strings.ReplaceAll(src, old, newStr) },
}

// semverParts is what sprig's semver returns to a template, its accessors
// named as Masterminds/semver's Version names them.
type semverParts struct{ v *goversion.Version }

func (s semverParts) Major() int64       { return s.v.Segments64()[0] }
func (s semverParts) Minor() int64       { return s.v.Segments64()[1] }
func (s semverParts) Patch() int64       { return s.v.Segments64()[2] }
func (s semverParts) Prerelease() string { return s.v.Prerelease() }
func (s semverParts) Metadata() string   { return s.v.Metadata() }
func (s semverParts) Original() string   { return s.v.Original() }

// templateSemver parses a version as sprig's semver does; a version that
// does not parse fails the template.
func templateSemver(version string) (semverParts, error) {
	v, err := goversion.NewSemver(version)
	if err != nil {
		return semverParts{}, err
	}
	return semverParts{v}, nil
}

// titleCase upper-cases the first rune only (sprig's title semantics
// are per-word, but registry usage is single-word OS names).
func titleCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ResolveSpec evaluates the package definition for the given version on
// linux/GOARCH and returns the download plan. version is the upstream
// tag (with any version_prefix still attached).
func (p *AquaPackage) ResolveSpec(version string) (*InstallSpec, error) {
	return p.resolveSpecFor(version, runtime.GOARCH)
}

// resolveSpecFor is ResolveSpec with the arch injectable for tests.
func (p *AquaPackage) resolveSpecFor(version, goarch string) (*InstallSpec, error) {
	d, err := p.flatten(version)
	if err != nil {
		return nil, err
	}
	if err := d.fenced(version, goarch); err != nil {
		return nil, err
	}
	return d.spec(p, version, goarch, hostLibc())
}

// flatDef is the package definition after version-override resolution:
// one concrete set of fields for the version being installed.
type flatDef struct {
	replacements  map[string]string
	checksum      *AquaChecksum
	typ           string
	repoOwner     string
	repoName      string
	asset         string
	url           string
	format        string
	versionPrefix string
	errorMessage  string
	// The scope fields name the override that set each template field
	// ("version_overrides[2].", "version_overrides[2].overrides[0]."),
	// empty for the root, so a template error names the field without
	// quoting its text.
	scope          string
	assetScope     string
	urlScope       string
	filesScope     string
	checksumScope  string
	overridesScope string
	files          []AquaFile
	overrides      []AquaOverride
	supportedEnvs  []string
	noAsset        bool
}

// displayRef renders owner/repo and version, catalog text, for an error.
func (d *flatDef) displayRef(version string) string {
	return textsafe.SanitizeSingleLine(d.repoOwner + "/" + d.repoName + " " + version)
}

// fenced reports the refusal upstream declares for this variant on
// linux/goarch: no asset, an error message, or an arch outside
// supported_envs.
func (d *flatDef) fenced(version, goarch string) error {
	switch {
	case d.noAsset:
		return fmt.Errorf("aqua: %s ships no asset", d.displayRef(version))
	case d.errorMessage != "":
		return fmt.Errorf("aqua: %s is refused upstream: %s", d.displayRef(version),
			strings.TrimSpace(textsafe.SanitizeSingleLine(d.errorMessage)))
	case !envSupported(d.supportedEnvs, goarch):
		return fmt.Errorf("aqua: %s not available for linux/%s", d.displayRef(version), goarch)
	}
	return nil
}

// spec renders the install plan of a variant upstream does not fence off,
// refusing what the installer does not implement. It applies the platform
// override to d, so a caller resolving several platforms passes a copy each.
func (d *flatDef) spec(p *AquaPackage, version, goarch, libc string) (*InstallSpec, error) {
	d.applyOverride(goarch, libc)
	if d.typ == aquaTypeGitHubArchive {
		// aqua reads a repository archive as tar.gz whatever format the
		// definition carries (PackageInfo.GetFormat in aquaproj/aqua).
		d.format = "tar.gz"
	}

	vars := templateVars{
		Version: version,
		SemVer:  strings.TrimPrefix(version, d.versionPrefix),
		OS:      replaced(d.replacements, goosLinux),
		Arch:    replaced(d.replacements, goarch),
		GOOS:    goosLinux,
		GOARCH:  goarch,
		Format:  formatExt(d.format),
	}

	artifact, err := d.artifactURL(p, &vars)
	if err != nil {
		return nil, err
	}
	vars.Asset = lastPathSegment(artifact)
	stem, inferred := unpack.FormatOf(vars.Asset)
	vars.AssetWithoutExt = stem
	spec := &InstallSpec{URL: artifact, Format: cmp.Or(canonicalFormat(d.format), inferred)}
	if !extractable(spec.Format) {
		return nil, fmt.Errorf("aqua: format %q is not supported", textsafe.SanitizeSingleLine(spec.Format))
	}

	if err := d.resolveFiles(p, spec, &vars); err != nil {
		return nil, err
	}
	if err := d.resolveChecksum(spec, &vars); err != nil {
		return nil, err
	}
	return spec, nil
}

// resolveFiles renders the declared binary files into spec. With none
// declared it is one binary named as aqua's defaultCmdName does: the last
// segment of the package name, else the variant's repository name
// (pkg/config/registry/package_info.go in aquaproj/aqua).
func (d *flatDef) resolveFiles(p *AquaPackage, spec *InstallSpec, vars *templateVars) error {
	files, nameField := d.files, d.filesScope+"files[].name"
	if len(files) == 0 {
		name := d.repoName
		nameField = "repo_name"
		if p.Name != "" {
			name, nameField = p.Name[strings.LastIndex(p.Name, "/")+1:], "name"
		}
		files = []AquaFile{{Name: name}}
	}
	spec.fromURL = make([]bool, len(files))
	for i, f := range files {
		if strings.ContainsFunc(f.Name, unicode.IsControl) {
			return fmt.Errorf("aqua: %s contains a control character", nameField)
		}
		src := f.Src
		if src != "" {
			field := d.filesScope + "files[].src"
			fv := *vars
			fv.FileName = f.Name
			s, err := renderTemplate(field, src, &fv)
			if err != nil {
				return err
			}
			src, spec.fromURL[i] = s, rendersAsset(src, &fv, s)
		}
		spec.Files = append(spec.Files, AquaFile{Name: f.Name, Src: src})
	}
	return nil
}

// rendersAsset reports whether tmpl, which rendered as got, may carry any part
// of the artifact's file name: it renders tmpl again with that name emptied.
// The template funcs are pure, so an equal result was computed without the
// name, and a failed render counts as carrying it. Emptying rather than
// altering the name catches a template that keeps only a prefix of it.
func rendersAsset(tmpl string, vars *templateVars, got string) bool {
	if vars.Asset == "" && vars.AssetWithoutExt == "" {
		return false
	}
	probe := *vars
	probe.Asset, probe.AssetWithoutExt = "", ""
	again, err := renderTemplate("", tmpl, &probe)
	return err != nil || again != got
}

// resolveChecksum fills spec's checksum fields from a configured, enabled
// checksum. A CONFIGURED checksum must resolve or the install fails —
// silently downgrading to an unverified install on a template error or
// unknown type would hide exactly the tampering the checksum exists to
// catch. The declaration is recorded on the spec even when resolution
// fails, so no later stage can mistake it for an artifact that was never
// meant to be verified.
func (d *flatDef) resolveChecksum(spec *InstallSpec, vars *templateVars) error {
	c := d.checksum
	if c == nil || (c.Enabled != nil && !*c.Enabled) {
		// No declaration, or upstream explicitly disabled verification
		// for this package: the install path logs the unverified path
		// loudly instead of resolving anything here.
		return nil
	}
	spec.ChecksumDeclared = true
	if c.Algorithm == "" {
		return errors.New("aqua: checksum configured without an algorithm")
	}
	if _, ok := checksumAlgs[c.Algorithm]; !ok {
		return fmt.Errorf("aqua: unsupported checksum algorithm %q", textsafe.SanitizeSingleLine(c.Algorithm))
	}
	if _, _, err := checksumPattern(d.checksumScope, c.FileFormat, c.Pattern); err != nil {
		return err
	}
	cvars := *vars
	if c.Replacements != nil {
		repl := map[string]string{}
		if len(c.Replacements) > 0 {
			maps.Copy(repl, d.replacements)
		}
		maps.Copy(repl, c.Replacements)
		cvars.OS, cvars.Arch = replaced(repl, goosLinux), replaced(repl, vars.GOARCH)
	}
	cu, err := d.checksumURL(c, &cvars)
	if err != nil {
		return err
	}
	spec.ChecksumURL = cu
	spec.ChecksumAlg = c.Algorithm
	spec.ChecksumFileFormat = c.FileFormat
	if c.Pattern != nil {
		spec.ChecksumPattern = *c.Pattern
	}
	return nil
}

// checksumPattern compiles the checksum and file patterns of a "regexp"
// file format; both are nil for the other formats, and file is nil when
// the pattern has none. An unknown format, or a pattern that does not
// compile or has no capture group, is refused naming the field under scope.
func checksumPattern(scope, format string, pat *AquaChecksumPattern) (sum, file *regexp.Regexp, err error) {
	switch format {
	case "", checksumFormatRaw:
		return nil, nil, nil
	case checksumFormatRegexp:
	default:
		return nil, nil, fmt.Errorf("aqua: %schecksum.file_format %q is not supported", scope, textsafe.SanitizeSingleLine(format))
	}
	if pat == nil || pat.Checksum == "" {
		return nil, nil, fmt.Errorf("aqua: %schecksum.file_format regexp has no pattern.checksum", scope)
	}
	if sum, err = compileCapture(pat.Checksum); err != nil {
		return nil, nil, fmt.Errorf("aqua: %schecksum.pattern.checksum %w", scope, err)
	}
	if pat.File != "" {
		if file, err = compileCapture(pat.File); err != nil {
			return nil, nil, fmt.Errorf("aqua: %schecksum.pattern.file %w", scope, err)
		}
	}
	return sum, file, nil
}

// compileCapture compiles a pattern whose first capture group is the value
// it extracts. The error quotes no catalog text.
func compileCapture(pattern string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, errors.New("does not compile")
	}
	if re.NumSubexp() == 0 {
		return nil, errors.New("has no capture group")
	}
	return re, nil
}

// flatten resolves version_overrides: the first override whose prefix and
// version_constraint match wins; no match (or none defined) keeps the root
// fields when the root's prefix and constraint allow the version.
func (p *AquaPackage) flatten(version string) (*flatDef, error) {
	d := p.rootDef()
	if p.VersionConstr == "" || branchMatches(p.VersionConstr, version, d.versionPrefix) {
		return d, nil
	}
	for i := range p.VersionOverrides {
		vo := &p.VersionOverrides[i]
		prefix := d.versionPrefix
		if vo.VersionPrefix != nil {
			prefix = *vo.VersionPrefix
		}
		if !branchMatches(vo.VersionConstr, version, prefix) {
			continue
		}
		d.applyVersionOverride(i, vo)
		return d, nil
	}
	return nil, fmt.Errorf("aqua: no version_override matches %q", textsafe.SanitizeSingleLine(version))
}

// branchMatches is aqua's test of one root or override branch: a version
// without the branch's own version_prefix is not the branch's, else its
// constraint decides (SetVersion in pkg/config/registry/version_override.go
// in aquaproj/aqua).
func branchMatches(constraint, version, prefix string) bool {
	return strings.HasPrefix(version, prefix) && evalConstraint(constraint, version, prefix)
}

// rootDef is the definition's root fields before any override.
func (p *AquaPackage) rootDef() *flatDef {
	return &flatDef{
		typ:           p.Type,
		repoOwner:     p.RepoOwner,
		repoName:      p.RepoName,
		asset:         p.Asset,
		url:           p.URL,
		format:        p.Format,
		files:         p.Files,
		replacements:  p.Replacements,
		overrides:     p.Overrides,
		supportedEnvs: p.SupportedEnvs,
		checksum:      p.Checksum,
		noAsset:       p.NoAsset,
		versionPrefix: p.VersionPrefix,
	}
}

// applyVersionOverride overlays version_overrides[i]'s non-nil fields onto
// the flat definition.
func (d *flatDef) applyVersionOverride(i int, vo *AquaVersionOverride) {
	d.scope = fmt.Sprintf("version_overrides[%d].", i)
	if vo.Type != "" {
		d.typ = vo.Type
	}
	if vo.RepoOwner != "" {
		d.repoOwner = vo.RepoOwner
	}
	if vo.RepoName != "" {
		d.repoName = vo.RepoName
	}
	if vo.Asset != nil {
		d.asset, d.assetScope = *vo.Asset, d.scope
	}
	if vo.URL != nil {
		d.url, d.urlScope = *vo.URL, d.scope
	}
	if vo.Format != nil {
		d.format = *vo.Format
	}
	if vo.Files != nil {
		d.files, d.filesScope = vo.Files, d.scope
	}
	if vo.Replacements != nil {
		d.replacements = *vo.Replacements
	}
	if vo.Overrides != nil {
		d.overrides, d.overridesScope = vo.Overrides, d.scope
	}
	if vo.SupportedEnvs != nil {
		d.supportedEnvs = vo.SupportedEnvs
	}
	if vo.Checksum != nil {
		d.checksum, d.checksumScope = vo.Checksum, d.scope
	}
	if vo.NoAsset != nil {
		d.noAsset = *vo.NoAsset
	}
	if vo.VersionPrefix != nil {
		d.versionPrefix = *vo.VersionPrefix
	}
	if vo.ErrorMessage != nil {
		d.errorMessage = *vo.ErrorMessage
	}
}

// applyOverride merges the first override matching linux/goarch on a host
// with libc into the flat definition.
func (d *flatDef) applyOverride(goarch, libc string) {
	for i := range d.overrides {
		if o := &d.overrides[i]; o.matches(goarch, libc) {
			d.mergeOverride(o, fmt.Sprintf("%soverrides[%d].", d.overridesScope, i))
			return
		}
	}
}

// matches is aqua's Override.Match for linux/goarch on a host with libc
// (pkg/config/registry/override.go in aquaproj/aqua).
func (o *AquaOverride) matches(goarch, libc string) bool {
	if (o.GOOS != "" && o.GOOS != goosLinux) || (o.GOArch != "" && o.GOArch != goarch) {
		return false
	}
	if o.Envs != nil && (len(o.Envs) == 0 || !envSupported(o.Envs, goarch)) {
		return false
	}
	return !slices.ContainsFunc(o.Variants, func(v AquaVariant) bool {
		return v.Key != "libc" || v.Value != libc
	})
}

// The libc values aqua's libc variant compares.
const (
	libcGlibc = "glibc"
	libcMusl  = "musl"
)

// hostLibc is the libc this host runs, detected once by aqua's loader
// paths (pkg/runtime/libc_linux.go in aquaproj/aqua): musl first, since a
// host with both (Alpine with gcompat) runs musl binaries. Neither found is
// "", which matches no libc override. aqua's last resort, `ldd --version`,
// is not run, so a host whose loader sits elsewhere takes the overrides
// that name no libc.
var hostLibc = sync.OnceValue(func() string {
	return detectLibc(func(p string) bool { _, err := os.Stat(p); return err == nil })
})

func detectLibc(exists func(string) bool) string {
	for _, c := range []struct {
		libc  string
		paths []string
	}{
		{libcMusl, []string{"/lib/ld-musl-x86_64.so.1", "/lib/ld-musl-aarch64.so.1", "/lib/libc.musl-x86_64.so.1", "/lib/libc.musl-aarch64.so.1"}},
		{libcGlibc, []string{"/lib64/ld-linux-x86-64.so.2", "/lib/ld-linux-x86-64.so.2", "/lib/ld-linux-aarch64.so.1", "/lib/ld-linux-armhf.so.3"}},
	} {
		if slices.ContainsFunc(c.paths, exists) {
			return c.libc
		}
	}
	return ""
}

// mergeOverride overlays a matched platform override's set fields
// onto the flat definition; replacement maps merge rather than replace.
// scope names the override for the template fields it sets.
func (d *flatDef) mergeOverride(o *AquaOverride, scope string) {
	if o.Type != "" {
		d.typ = o.Type
	}
	if o.Asset != "" {
		d.asset, d.assetScope = o.Asset, scope
	}
	if o.URL != "" {
		d.url, d.urlScope = o.URL, scope
	}
	if o.Format != "" {
		d.format = o.Format
	}
	if o.Files != nil {
		d.files, d.filesScope = o.Files, scope
	}
	if o.Replacements != nil {
		// Override replacements MERGE onto the base map (aqua
		// semantics: linux-specific arm64->aarch64 on top of the
		// root's amd64->x86_64).
		merged := make(map[string]string, len(d.replacements)+len(o.Replacements))
		maps.Copy(merged, d.replacements)
		maps.Copy(merged, o.Replacements)
		d.replacements = merged
	}
	if o.Checksum != nil {
		d.checksum, d.checksumScope = o.Checksum, scope
	}
}

// errPackageType is a package type the aqua source does not install.
var errPackageType = errors.New("aqua: unsupported package type")

// errAquaRepo refuses a repository whose GitHub URLs cannot be built: they
// take repo_owner and repo_name as they are.
var errAquaRepo = errors.New("aqua: repo_owner and repo_name must each be one GitHub name: ASCII letters, digits, '.', '-' or '_', not '.' or '..', and not led by '-'")

// githubRepo is the owner/repo path of d's GitHub URLs.
func (d *flatDef) githubRepo() (string, error) {
	if !validRepoPart(d.repoOwner) || !validRepoPart(d.repoName) {
		return "", errAquaRepo
	}
	return d.repoOwner + "/" + d.repoName, nil
}

// artifactURL renders the download URL for the definition: http types
// carry a full url template; the GitHub types build theirs in
// githubArtifactURL.
func (d *flatDef) artifactURL(p *AquaPackage, vars *templateVars) (string, error) {
	switch d.typ {
	case aquaTypeHTTP:
		if d.url == "" {
			return "", errors.New("aqua: http package without url")
		}
		return renderTemplate(d.urlScope+"url", d.url, vars)
	case aquaTypeGitHubRelease, aquaTypeGitHubContent, aquaTypeGitHubArchive:
		return d.githubArtifactURL(p, vars)
	default:
		return "", fmt.Errorf("%w %q", errPackageType, textsafe.SanitizeSingleLine(d.typ))
	}
}

// githubArtifactURL is artifactURL for the GitHub types: github_release
// composes the release download URL from the asset template;
// github_content downloads a raw file from the repo at the version tag;
// github_archive downloads the repository's source archive at that tag.
func (d *flatDef) githubArtifactURL(p *AquaPackage, vars *templateVars) (string, error) {
	repo, err := d.githubRepo()
	if err != nil {
		return "", err
	}
	switch d.typ {
	case aquaTypeGitHubRelease:
		if d.asset == "" {
			return "", errors.New("aqua: github_release package without asset")
		}
		asset, err := renderTemplate(d.assetScope+"asset", d.asset, vars)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("https://github.com/%s/releases/download/%s/%s",
			repo, vars.Version, asset), nil
	case aquaTypeGitHubContent:
		if p.Path == "" {
			return "", errors.New("aqua: github_content package without path")
		}
		path, err := renderTemplate("path", p.Path, vars)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s",
			repo, vars.Version, path), nil
	default:
		return fmt.Sprintf("https://github.com/%s/archive/refs/tags/%s.tar.gz",
			repo, vars.Version), nil
	}
}

// checksumURL renders the checksum artifact URL. Every failure mode —
// an unsupported type, a template error, a template that renders empty —
// is an error, never an empty URL the install path could read as "this
// artifact needs no verification".
func (d *flatDef) checksumURL(c *AquaChecksum, vars *templateVars) (string, error) {
	scope := d.checksumScope
	switch c.Type {
	case aquaTypeGitHubRelease:
		repo, err := d.githubRepo()
		if err != nil {
			return "", err
		}
		asset, err := renderTemplate(scope+"checksum.asset", c.Asset, vars)
		if err != nil {
			return "", err
		}
		if asset == "" {
			return "", fmt.Errorf("aqua: %schecksum.asset template rendered empty", scope)
		}
		return fmt.Sprintf("https://github.com/%s/releases/download/%s/%s",
			repo, vars.Version, asset), nil
	case aquaTypeHTTP:
		u, err := renderTemplate(scope+"checksum.url", c.URL, vars)
		if err != nil {
			return "", err
		}
		if u == "" {
			return "", fmt.Errorf("aqua: %schecksum.url template rendered empty", scope)
		}
		return u, nil
	default:
		return "", fmt.Errorf("aqua: unsupported checksum type %q", textsafe.SanitizeSingleLine(c.Type))
	}
}

// renderTemplate executes an aqua Go template with the standard vars
// and helper funcs. A template can be a URL carrying a credential, and the
// parser's and executor's messages quote it, so a failure names only the
// field and the operation.
func renderTemplate(field, tmpl string, vars *templateVars) (string, error) {
	t, err := template.New("aqua").Funcs(aquaTemplateFuncs).Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("aqua: %s template does not parse", field)
	}
	var b strings.Builder
	if err := t.Execute(&b, vars); err != nil {
		return "", fmt.Errorf("aqua: %s template failed to execute", field)
	}
	return b.String(), nil
}

// evalConstraint evaluates an aqua version_constraint expression
// ("true", "false", `semver(">= 1.2")`, boolean combinations) against
// the version. Unparseable expressions or versions yield false — the
// caller then falls through to the next override, and installation
// fails with a clear "no override matches" error rather than a wrong
// asset URL.
func evalConstraint(constraint, version, prefix string) bool {
	switch strings.TrimSpace(constraint) {
	case "", "true":
		return true
	case "false":
		return false
	}
	out, err := evalExpr(constraint, version, prefix)
	if err != nil {
		return false
	}
	b, ok := out.(bool)
	return ok && b
}

// evalVersionFilter evaluates an aqua version_filter expression against
// a candidate version tag. Errors count as "filtered out".
func evalVersionFilter(filter, version, prefix string) bool {
	if strings.TrimSpace(filter) == "" {
		return true
	}
	out, err := evalExpr(filter, version, prefix)
	if err != nil {
		return false
	}
	b, ok := out.(bool)
	return ok && b
}

// evalExpr runs an expr-lang expression with aqua's environment: the
// Version string, a semver(constraint) matcher bound to that version,
// and SemVer, the version without its prefix. The semver matcher uses
// hashicorp/go-version — the SAME library aqua binds (its
// pkg/expr/version_compare.go) — because prerelease semantics differ
// across semver libraries (Masterminds excludes prereleases from plain
// ranges; go-version compares them), and registry version_overrides
// were authored against aqua's behavior.
func evalExpr(src, version, prefix string) (any, error) {
	semverStr := strings.TrimPrefix(version, prefix)
	env := map[string]any{
		"Version":           version,
		"SemVer":            semverStr,
		"semver":            func(constraint string) bool { return checkConstraint(constraint, semverStr) },
		"semverWithVersion": func(constraint, ver string) bool { return checkConstraint(constraint, strings.TrimPrefix(ver, "v")) },
		"trimPrefix":        strings.TrimPrefix,
	}
	prog, err := expr.Compile(src, expr.Env(env), expr.AllowUndefinedVariables())
	if err != nil {
		return nil, err
	}
	return expr.Run(prog, env)
}

// commitHashRe matches full git commit hashes, which aqua's comparator
// rejects outright (not comparable as versions).
var commitHashRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// constraintOps is aqua's operator table, in aqua's match order
// (two-char operators first so ">=" isn't misparsed as ">").
var constraintOps = []struct {
	cmp func(a, b *goversion.Version) bool
	op  string
}{
	{func(a, b *goversion.Version) bool { return a.GreaterThanOrEqual(b) }, ">="},
	{func(a, b *goversion.Version) bool { return a.LessThanOrEqual(b) }, "<="},
	{func(a, b *goversion.Version) bool { return !a.Equal(b) }, "!="},
	{func(a, b *goversion.Version) bool { return a.GreaterThan(b) }, ">"},
	{func(a, b *goversion.Version) bool { return a.LessThan(b) }, "<"},
	{func(a, b *goversion.Version) bool { return a.Equal(b) }, "="},
}

// checkConstraint evaluates an aqua version constraint ("<= 2.27.0",
// ">= 1.0, < 2.0") against a version. This is a direct port of aqua's
// pkg/expr/version_compare.go compare(): comma = AND, six operators,
// direct go-version Compare semantics (prereleases order by semver
// precedence — deliberately NOT go-version's Constraints.Check, whose
// prerelease gating aqua does not use), commit hashes never match, and
// an unparseable constraint or version is false.
func checkConstraint(constraint, ver string) bool {
	if commitHashRe.MatchString(ver) {
		return false
	}
	v, err := goversion.NewVersion(ver)
	if err != nil {
		return false
	}
	for part := range strings.SplitSeq(strings.TrimSpace(constraint), ",") {
		if !satisfiesConstraint(v, strings.TrimSpace(part)) {
			return false
		}
	}
	return true
}

// satisfiesConstraint reports whether v meets a single "<op> <bound>"
// constraint. An unknown operator or unparseable bound fails soft
// (false) — aqua panics on an unknown operator; we do not.
func satisfiesConstraint(v *goversion.Version, c string) bool {
	for _, comp := range constraintOps {
		rest := strings.TrimPrefix(c, comp.op)
		if rest == c {
			continue
		}
		bound, err := goversion.NewVersion(strings.TrimSpace(rest))
		if err != nil {
			return false
		}
		return comp.cmp(v, bound)
	}
	return false
}

// envSupported reports whether linux/goarch is inside supported_envs.
// An empty list means all platforms. Entries may be "all", a GOOS, a
// GOOS/GOARCH pair, or a bare GOARCH (which matches any OS of that
// arch, per aqua's semantics).
func envSupported(envs []string, goarch string) bool {
	if len(envs) == 0 {
		return true
	}
	return slices.ContainsFunc(envs, func(e string) bool {
		return e == "all" || e == goosLinux || e == goarch || e == goosLinux+"/"+goarch
	})
}

// replaced maps a template var through the replacements table.
func replaced(repl map[string]string, key string) string {
	if v, ok := repl[key]; ok {
		return v
	}
	return key
}

// formatExt converts an aqua format to the extension templates splice
// into asset names ({{.Format}}). "raw" has no extension.
func formatExt(format string) string {
	if format == formatRaw {
		return ""
	}
	return format
}

// lastPathSegment returns the final segment of a URL's path, the asset name a
// checksum list keys on; the query and fragment are not part of it.
func lastPathSegment(u string) string {
	if pu, err := url.Parse(u); err == nil {
		u = pu.Path
	}
	if _, seg, found := strings.CutLast(u, "/"); found {
		return seg
	}
	return u
}

// SupportsLinux reports whether the definition claims support for
// linux/goarch at the root level (supported_envs; empty = everywhere).
// A static, offline check — no version rendering. Used by catalog
// verification.
func (p *AquaPackage) SupportsLinux(goarch string) bool {
	return envSupported(p.SupportedEnvs, goarch)
}

// Verify reports, offline, why the definition cannot install on linux: a
// variant (the root or a version override a version can select) whose
// version_prefix forms no valid version or which resolves, through
// ResolveSpec's code on amd64 and arm64 (and musl when an override names a
// libc), to something the installer does not implement; or a listed goarch,
// or with none listed every goarch, that no variant installs on. Variants
// upstream fences off, or that switch to another installer's type, are skipped.
func (p *AquaPackage) Verify(goarches ...string) error {
	installs := map[string]bool{}
	for _, d := range p.variants() {
		if err := p.verifyVariant(d, installs); err != nil {
			return err
		}
	}
	for _, arch := range goarches {
		if !installs[arch] {
			return fmt.Errorf("aqua: no version installs on linux/%s", arch)
		}
	}
	if len(installs) == 0 {
		return errors.New("aqua: no version installs on linux")
	}
	return nil
}

// verifyVariant resolves d on every platform Verify covers, marking in
// installs each goarch it installs on, or returns the first refusal labelled
// with d's scope.
func (p *AquaPackage) verifyVariant(d *flatDef, installs map[string]bool) error {
	version := d.versionPrefix + "v0.0.0"
	label := cmp.Or(strings.TrimSuffix(d.scope, "."), "root")
	if !validVersion(SourceAqua+":", version) {
		return fmt.Errorf("aqua: version_prefix does not form a release tag (%s)", label)
	}
	libcs := []string{libcGlibc}
	if hasVariants(d.overrides) {
		libcs = append(libcs, libcMusl)
	}
	for _, arch := range []string{goarchAMD64, goarchARM64} {
		for _, libc := range libcs {
			v := *d
			if v.fenced(version, arch) != nil {
				continue
			}
			_, err := v.spec(p, version, arch, libc)
			switch {
			case err == nil:
				installs[arch] = true
			case errors.Is(err, errPackageType) && v.typ != p.Type:
			default:
				return fmt.Errorf("%w (%s on %s)", err, label, platformName(arch, libc, len(libcs) > 1))
			}
		}
	}
	return nil
}

// platformName names linux/arch in a Verify error, with libc when Verify
// resolved more than one.
func platformName(arch, libc string, withLibc bool) string {
	if withLibc {
		return "linux/" + arch + " " + libc
	}
	return "linux/" + arch
}

// hasVariants reports whether an override matches on a variant.
func hasVariants(overrides []AquaOverride) bool {
	for i := range overrides {
		if len(overrides[i].Variants) > 0 {
			return true
		}
	}
	return false
}

// variants lists the flat definitions flatten can return, in its order: the
// root unless its constraint is "false", then, when the root does not match
// every version, each version override up to the first that does.
func (p *AquaPackage) variants() []*flatDef {
	every := func(c string) bool { c = strings.TrimSpace(c); return c == "" || c == "true" }
	never := func(c string) bool { return strings.TrimSpace(c) == "false" }
	if every(p.VersionConstr) {
		return []*flatDef{p.rootDef()}
	}
	var out []*flatDef
	if !never(p.VersionConstr) {
		out = append(out, p.rootDef())
	}
	for i := range p.VersionOverrides {
		vo := &p.VersionOverrides[i]
		if never(vo.VersionConstr) {
			continue
		}
		d := p.rootDef()
		d.applyVersionOverride(i, vo)
		out = append(out, d)
		if every(vo.VersionConstr) {
			break
		}
	}
	return out
}

// CheckTemplates parses (without executing) every Go template the
// definition carries — asset, url, path, checksum asset/url, file
// srcs, across version overrides and the platform overrides at both
// levels — and compiles every enabled checksum's file format pattern,
// so catalog verification can catch drift offline. Returns the first
// error.
func (p *AquaPackage) CheckTemplates() error {
	pairs := make([][2]string, 0, 1+len(p.Overrides)+len(p.VersionOverrides))
	pairs = append(pairs, [2]string{"path", p.Path})
	pairs = append(pairs, templatePairs("", &p.Asset, &p.URL, p.Checksum, p.Files)...)
	pairs = append(pairs, platformOverridePairs("", p.Overrides)...)
	for i := range p.VersionOverrides {
		pairs = append(pairs, overrideTemplatePairs(i, &p.VersionOverrides[i])...)
	}
	for _, pr := range pairs {
		if pr[1] == "" {
			continue
		}
		if _, err := template.New("aqua").Funcs(aquaTemplateFuncs).Parse(pr[1]); err != nil {
			return fmt.Errorf("aqua: %s template does not parse", pr[0])
		}
	}
	if err := checksumPatternsIn("", p.Checksum, p.Overrides); err != nil {
		return err
	}
	for i := range p.VersionOverrides {
		vo := &p.VersionOverrides[i]
		if err := checksumPatternsIn(fmt.Sprintf("version_overrides[%d].", i), vo.Checksum, vo.Overrides); err != nil {
			return err
		}
	}
	return nil
}

// checksumPatternsIn checks the checksum file format and pattern of c and
// of each platform override's checksum under scope; a disabled checksum is
// never read, so it is skipped.
func checksumPatternsIn(scope string, c *AquaChecksum, overrides []AquaOverride) error {
	check := func(scope string, c *AquaChecksum) error {
		if c == nil || (c.Enabled != nil && !*c.Enabled) {
			return nil
		}
		_, _, err := checksumPattern(scope, c.FileFormat, c.Pattern)
		return err
	}
	if err := check(scope, c); err != nil {
		return err
	}
	for i := range overrides {
		if err := check(fmt.Sprintf("%soverrides[%d].", scope, i), overrides[i].Checksum); err != nil {
			return err
		}
	}
	return nil
}

// overrideTemplatePairs collects the template fields of version override i
// and of its platform overrides.
func overrideTemplatePairs(i int, vo *AquaVersionOverride) [][2]string {
	scope := fmt.Sprintf("version_overrides[%d].", i)
	pairs := templatePairs(scope, vo.Asset, vo.URL, vo.Checksum, vo.Files)
	return append(pairs, platformOverridePairs(scope, vo.Overrides)...)
}

// platformOverridePairs collects the template fields of each platform
// override under scope.
func platformOverridePairs(scope string, overrides []AquaOverride) [][2]string {
	pairs := make([][2]string, 0, len(overrides))
	for i := range overrides {
		o := &overrides[i]
		pairs = append(pairs, templatePairs(fmt.Sprintf("%soverrides[%d].", scope, i), &o.Asset, &o.URL, o.Checksum, o.Files)...)
	}
	return pairs
}

// templatePairs names each template field under scope; a nil field is unset.
func templatePairs(scope string, asset, rawURL *string, c *AquaChecksum, files []AquaFile) [][2]string {
	pairs := make([][2]string, 0, 4+len(files))
	if asset != nil {
		pairs = append(pairs, [2]string{scope + "asset", *asset})
	}
	if rawURL != nil {
		pairs = append(pairs, [2]string{scope + "url", *rawURL})
	}
	if c != nil {
		pairs = append(pairs, [2]string{scope + "checksum.asset", c.Asset}, [2]string{scope + "checksum.url", c.URL})
	}
	for _, f := range files {
		pairs = append(pairs, [2]string{scope + "files[].src", f.Src})
	}
	return pairs
}
