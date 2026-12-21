//go:build linux

package pin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigValidationRefusesEachBrokenField pins New's validation: one row per
// rule, each refused at construction with an error naming the field, rather
// than after a download.
func TestConfigValidationRefusesEachBrokenField(t *testing.T) {
	tests := map[string]struct {
		mutate  func(*Config)
		wantErr string
	}{
		"no name":                  {mutate: func(c *Config) { c.Name = "" }, wantErr: "Name is required"},
		"name with a separator":    {mutate: func(c *Config) { c.Name = "a/b" }, wantErr: "single path component"},
		"dot-prefixed name":        {mutate: func(c *Config) { c.Name = ".hidden" }, wantErr: "must not start with a dot"},
		"parent name":              {mutate: func(c *Config) { c.Name = ".." }, wantErr: `must not be ".."`},
		"name splitting PATH":      {mutate: func(c *Config) { c.Name = "tool:kit" }, wantErr: "PATH list separator"},
		"no arch tokens":           {mutate: func(c *Config) { c.ArchTokens = nil }, wantErr: "ArchTokens is required"},
		"no url template":          {mutate: func(c *Config) { c.URLTemplate = "" }, wantErr: "URLTemplate is required"},
		"url without version":      {mutate: func(c *Config) { c.URLTemplate = "https://x/a-{arch}.zip" }, wantErr: "{version}"},
		"url with no scheme":       {mutate: func(c *Config) { c.URLTemplate = "x/{version}.zip" }, wantErr: "https URL"},
		"plain http url":           {mutate: func(c *Config) { c.URLTemplate = "http://x/{version}/a-{arch}.zip" }, wantErr: "https URL"},
		"url with no host":         {mutate: func(c *Config) { c.URLTemplate = "https:///{version}.zip" }, wantErr: "no host"},
		"url of an unknown format": {mutate: func(c *Config) { c.URLTemplate = "https://x/{version}/tool-{arch}" }, wantErr: "must end in .zip"},
		"url of a raw binary":      {mutate: func(c *Config) { c.URLTemplate = "https://x/{version}/tool-{arch}.exe" }, wantErr: "must end in .zip"},
		"url of a bare xz stream":  {mutate: func(c *Config) { c.URLTemplate = "https://x/{version}/tool-{arch}.xz" }, wantErr: "must end in .zip"},
		"url of a bare extension":  {mutate: func(c *Config) { c.URLTemplate = "https://x/{version}/.zip" }, wantErr: "must end in .zip"},
		"token hiding the extension": {mutate: func(c *Config) {
			c.URLTemplate = "https://x/{version}/tool-{arch}.zip"
			c.ArchTokens["amd64"] = "linux#"
		}, wantErr: "must end in .zip"},
		"no probe args":                       {mutate: func(c *Config) { c.ProbeArgs = nil }, wantErr: "ProbeArgs is required"},
		"absolute artifact dir":               {mutate: func(c *Config) { c.ArtifactDir = "/usr/bin" }, wantErr: "must be relative"},
		"escaping artifact dir":               {mutate: func(c *Config) { c.ArtifactDir = "../../etc" }, wantErr: "escape"},
		"missing version":                     {mutate: func(c *Config) { c.Version = "" }, wantErr: "Version"},
		"no digests":                          {mutate: func(c *Config) { c.Digests = nil }, wantErr: "Digests is required"},
		"missing root":                        {mutate: func(c *Config) { c.Root = "" }, wantErr: "Root is required"},
		"relative root":                       {mutate: func(c *Config) { c.Root = "tools" }, wantErr: "must be absolute"},
		"dot-dot ending root":                 {mutate: func(c *Config) { c.Root += "/x/.." }, wantErr: "must not contain"},
		"dot-dot inside root":                 {mutate: func(c *Config) { c.Root = "/srv/link/../tools" }, wantErr: "must not contain"},
		"dot-dot name in root":                {mutate: func(c *Config) { c.Root = "/srv/..tools" }},
		"root splitting PATH":                 {mutate: func(c *Config) { c.Root = "/srv/a:/tools" }, wantErr: "PATH list separator"},
		"absolute link dir":                   {mutate: func(c *Config) { c.LinkDir = "/usr/local/bin" }, wantErr: "must be relative"},
		"escaping link dir":                   {mutate: func(c *Config) { c.LinkDir = "../bin" }, wantErr: "escape"},
		"dot-dot in link dir":                 {mutate: func(c *Config) { c.LinkDir = "x/../bin" }, wantErr: "must not contain"},
		"dot-dot ending link dir":             {mutate: func(c *Config) { c.LinkDir = "bin/x/.." }, wantErr: "must not contain"},
		"empty former link dir":               {mutate: func(c *Config) { c.FormerLinkDirs = []string{""} }, wantErr: "FormerLinkDirs[0] is required"},
		"absolute former link dir":            {mutate: func(c *Config) { c.FormerLinkDirs = []string{"/usr/local/bin"} }, wantErr: "must be relative"},
		"escaping former link dir":            {mutate: func(c *Config) { c.FormerLinkDirs = []string{"old", "../bin"} }, wantErr: "FormerLinkDirs[1]"},
		"dot-dot in former link dir":          {mutate: func(c *Config) { c.FormerLinkDirs = []string{"x/../old"} }, wantErr: "must not contain"},
		"former link dir naming the link dir": {mutate: func(c *Config) { c.FormerLinkDirs = []string{"./" + testLinkDir + "/"} }, wantErr: "names LinkDir"},
		"link dir in the versions directory":  {mutate: func(c *Config) { c.LinkDir = toolName + versionsSuffix + "/bin" }, wantErr: "must not lie in " + toolName + versionsSuffix},
		"link dir naming the versions dir":    {mutate: func(c *Config) { c.LinkDir = "./" + toolName + versionsSuffix }, wantErr: "the versions directory"},
		"former link dir in the versions dir": {mutate: func(c *Config) { c.FormerLinkDirs = []string{toolName + versionsSuffix + "/old"} }, wantErr: "FormerLinkDirs[0]"},
		"link dir beside the versions dir":    {mutate: func(c *Config) { c.LinkDir = toolName + versionsSuffix + "-bin" }},
		"former link dir beside no link dir": {mutate: func(c *Config) {
			c.LinkDir = ""
			c.FormerLinkDirs = []string{testLinkDir}
		}},
		"no required assertion":  {mutate: func(c *Config) { c.Assertions = []Assertion{{Name: "a", Args: []string{"x"}}} }, wantErr: "no Required entry"},
		"no assertion at all":    {mutate: func(c *Config) { c.Assertions = nil }, wantErr: "no Required entry"},
		"assertion with no name": {mutate: func(c *Config) { c.Assertions[0].Name = "" }, wantErr: "has no Name"},
		"assertion with no args": {mutate: func(c *Config) { c.Assertions[0].Args = nil }, wantErr: "has no Args"},
		"duplicate assertion": {mutate: func(c *Config) {
			c.Assertions = append(c.Assertions, Assertion{Name: c.Assertions[0].Name, Args: []string{"x"}})
		}, wantErr: "two entries named"},
		"negative trusted uid":          {mutate: func(c *Config) { c.TrustedUIDs = []int{-1} }, wantErr: "is not a uid"},
		"env entry with no separator":   {mutate: func(c *Config) { c.Env = []string{"TOOLKIT_NO_UPDATE"} }, wantErr: "Env[0]"},
		"env entry with no name":        {mutate: func(c *Config) { c.Env = []string{"A=1", "=1"} }, wantErr: "Env[1]"},
		"env entry with a NUL":          {mutate: func(c *Config) { c.Env = []string{"A=1\x00B=2"} }, wantErr: "NUL"},
		"env entry setting PATH":        {mutate: func(c *Config) { c.Env = []string{"PATH=/usr/bin"} }, wantErr: "sets PATH"},
		"env entry with an empty value": {mutate: func(c *Config) { c.Env = []string{"TOOLKIT_NO_UPDATE="} }},
		"complete config":               {mutate: func(*Config) {}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := newFakeEnv(t).config()
			tc.mutate(c)
			_, err := New(c)
			switch {
			case tc.wantErr == "":
				if err != nil {
					t.Fatalf("New: %v", err)
				}
			case err == nil:
				t.Fatalf("New accepted a config with %s", name)
			case !strings.HasPrefix(err.Error(), "pin: ") || !strings.Contains(err.Error(), tc.wantErr):
				t.Errorf("error = %v, want one starting pin: and mentioning %q", err, tc.wantErr)
			}
		})
	}
}

// TestALinkDirBesideTheVersionsDirectoryKeepsItsLink pins the other side of the
// refusal of a link dir in the versions directory: one whose name only starts
// like that directory lies outside it, so its link is published at each start
// and the next start's sweep leaves the directory and an entry beside the link.
func TestALinkDirBesideTheVersionsDirectoryKeepsItsLink(t *testing.T) {
	env := newFakeEnv(t)
	linkDir := toolName + versionsSuffix + "-bin"
	link := filepath.Join(env.root, linkDir, toolName)
	marker := filepath.Join(env.root, linkDir, "marker")
	want := filepath.Join(env.versionDir(pinnedVersion), toolName)
	for start := 1; start <= 2; start++ {
		if err := env.manager(func(c *Config) { c.LinkDir = linkDir }).Ensure(t.Context()); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		if text, err := os.Readlink(link); err != nil || text != want {
			t.Errorf("after start %d, Readlink(%s) = %q, %v, want the pin's binary", start, link, text, err)
		}
		if start == 1 {
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}
	}
	if !exists(marker) {
		t.Errorf("the second start removed %s, an entry beside the link", marker)
	}
}

// TestConfigValidationOmitsTheRefusedValue keeps a credential pasted into
// the wrong environment variable out of New's error text.
func TestConfigValidationOmitsTheRefusedValue(t *testing.T) {
	const secret = "ghp_notARealToken123"
	tests := map[string]struct {
		mutate func(*Config)
		field  string
	}{
		"env entry with no separator": {mutate: func(c *Config) { c.Env = []string{secret} }, field: "Env[0]"},
		"version with a separator":    {mutate: func(c *Config) { c.Version = secret + "/x" }, field: "Version"},
		"template without a version": {
			mutate: func(c *Config) { c.URLTemplate = "https://" + secret + "@x.example/{arch}.zip?token=" + secret },
			field:  "URLTemplate",
		},
		"template with no scheme": {
			mutate: func(c *Config) { c.URLTemplate = secret + "@x.example/{version}/{arch}.zip" },
			field:  "URLTemplate",
		},
		"template that is not a URL": {
			mutate: func(c *Config) { c.URLTemplate = "https://x.example/{version}/%zz?token=" + secret },
			field:  "URLTemplate",
		},
		"template with a slash typed for the userinfo @": {
			mutate: func(c *Config) { c.URLTemplate = "https://user:" + secret + "/x.example/{version}/{arch}.zip" },
			field:  "URLTemplate",
		},
		"template without a version and a token in the path": {
			mutate: func(c *Config) { c.URLTemplate = "https://x.example/dl/" + secret + "/{arch}.zip" },
			field:  "URLTemplate",
		},
		"resolved URL with a token in the path that is not an archive": {
			mutate: func(c *Config) { c.URLTemplate = "https://x.example/" + secret + "/{version}/{arch}" },
			field:  "URLTemplate",
		},
		"template without a version and a token in the host": {
			mutate: func(c *Config) { c.URLTemplate = "https://" + secret + ".example/{arch}.zip" },
			field:  "URLTemplate",
		},
		"template with a token for a scheme": {
			mutate: func(c *Config) { c.URLTemplate = secret + "://x.example/{version}/{arch}.zip" },
			field:  "URLTemplate",
		},
		"resolved URL with a token in the host that is not an archive": {
			mutate: func(c *Config) { c.URLTemplate = "https://" + secret + ".example/{version}/{arch}" },
			field:  "URLTemplate",
		},
		"resolved URL that is not an archive": {
			mutate: func(c *Config) { c.URLTemplate = "https://" + secret + "@x.example/{version}/{arch}?token=" + secret },
			field:  "URLTemplate",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := newFakeEnv(t).config()
			tc.mutate(c)
			_, err := New(c)
			if err == nil {
				t.Fatalf("New accepted a config with %s", name)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Errorf("error = %v, want it to name %s", err, tc.field)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error = %v, must not contain the refused value", err)
			}
		})
	}
}

// TestFormatOfReadsTheURLExtension pins R12: the archive format comes from the
// last path segment of the URL New resolves, never its query or fragment.
func TestFormatOfReadsTheURLExtension(t *testing.T) {
	tests := map[string]string{
		"https://x/1.0/a-amd64.zip":        "zip",
		"https://x/1.0/a-amd64.ZIP":        "zip",
		"https://x/1.0/a-amd64.tar":        "tar",
		"https://x/1.0/a-amd64.tar.gz":     "tar.gz",
		"https://x/1.0/a-amd64.tgz":        "tar.gz",
		"https://x/1.0/a-amd64.tar.bz2":    "tar.bz2",
		"https://x/1.0/a-amd64.tbz2":       "tar.bz2",
		"https://x/1.0/a-amd64.tbz":        "tar.bz2",
		"https://x/1.0/a-amd64.zip?sig=1":  "zip",
		"https://x/1.0/a-amd64.tar.xz":     "tar.xz",
		"https://x/1.0/a-amd64.txz":        "tar.xz",
		"https://x/1.0/a-amd64.tar.zst":    "tar.zst",
		"https://x/1.0/a-amd64.zst":        "",
		"https://x/1.0/a-amd64.gz":         "",
		"https://x/1.0/a-amd64.bz2":        "",
		"https://x/1.0/a-amd64.xz":         "",
		"https://x/1.0/a-amd64.tar.gz.raw": "",
		"https://x/1.0/.tar.gz":            "",
		// U+0130 lowers to an ASCII i: a match on a lowered copy read
		// this as .zip.
		"https://x/1.0/a-amd64.z\u0130p":    "",
		"https://x/1.0.zip/a-amd64":         "",
		"https://x/1.0/a-amd64.tar.gz#frag": "tar.gz",
		"https://x/1.0/a-amd64#.zip":        "",
		"https://x/1.0/a.tar.gz?v=.zip":     "tar.gz",
	}
	for rawURL, want := range tests {
		t.Run(rawURL, func(t *testing.T) {
			got, ok := formatOf(rawURL)
			if got != want || ok != (want != "") {
				t.Errorf("formatOf(%q) = %q, %v, want %q", rawURL, got, ok, want)
			}
		})
	}
}

// TestNewJudgesTheFormatOnTheResolvedURL pins that the format New records is the
// one of the URL it fetches: an arch token that moves the last path segment
// moves the format with it.
func TestNewJudgesTheFormatOnTheResolvedURL(t *testing.T) {
	m := newFakeEnv(t).manager(func(c *Config) {
		c.URLTemplate = "https://x.example/dl/{version}/{arch}.zip"
		c.ArchTokens["amd64"] = "kiro.tar.gz?v="
	})
	if want := "https://x.example/dl/2.14.2/kiro.tar.gz?v=.zip"; m.archiveURL.Raw() != want {
		t.Errorf("archiveURL = %q, want %q", m.archiveURL.Raw(), want)
	}
	if m.format != formatTarGz {
		t.Errorf("format = %q, want %q: the fetched path ends in .tar.gz", m.format, formatTarGz)
	}
}

// TestValidateVersionConstrainsThePin pins the character set of the one value that is
// interpolated into BOTH a URL and a filesystem path.
func TestValidateVersionConstrainsThePin(t *testing.T) {
	tests := map[string]bool{
		"2.14.2":          true,
		"1.0.0-rc.1":      true,
		"1.0.0+build_7":   true,
		"v2":              true,
		"":                false,
		"../etc":          false,
		"2.14.2/x":        false,
		".hidden":         false,
		"a..b":            false,
		"2.14.2 ":         false,
		"2.14.2\n":        false,
		"2%2e14":          false,
		"2.14.2;rm -rf /": false,
	}
	for version, ok := range tests {
		t.Run(strings.ReplaceAll(version, "\n", "\\n"), func(t *testing.T) {
			err := validateVersion(version)
			if (err == nil) != ok {
				t.Errorf("validateVersion(%q) = %v, want ok=%v", version, err, ok)
			}
		})
	}
}

// FuzzValidateVersion pins the pin validator's security invariant on arbitrary input:
// anything it accepts must be safe to use as a single path component and must survive
// URL interpolation unchanged. This is the value that decides which directory under
// the installation root an install writes to.
func FuzzValidateVersion(f *testing.F) {
	for _, seed := range []string{
		"2.14.2", "", "..", "../..", "a/b", ".x", "1.0.0+b_7-rc.1",
		"\x00", "%2e%2e", strings.Repeat("9", 300), "２.１", "v1?x=1", "v1#f",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, version string) {
		if validateVersion(version) != nil {
			return
		}
		if version == "" {
			t.Fatal("validateVersion accepted an empty version")
		}
		if got := filepath.Clean(version); got != version {
			t.Fatalf("validateVersion accepted %q, which filepath.Clean rewrites to %q", version, got)
		}
		if base := filepath.Base(version); base != version {
			t.Fatalf("validateVersion accepted %q, whose base is %q, so it is not one path component", version, base)
		}
		joined := filepath.Join("/root", version)
		if !strings.HasPrefix(joined, "/root/") {
			t.Fatalf("validateVersion accepted %q, which escapes when joined: %q", version, joined)
		}
		if strings.ContainsAny(version, "/\\?#%&:@ \t\r\n") {
			t.Fatalf("validateVersion accepted %q, which carries a path or URL metacharacter", version)
		}
	})
}

// TestValidateRelPathAndComponent pins the two path guards every profile-supplied
// relative path and bare name goes through.
func TestValidateRelPathAndComponent(t *testing.T) {
	relTests := map[string]bool{
		"a/b/c":      true,
		".local/bin": true,
		"":           true,
		"/a":         false,
		"..":         false,
		"../a":       false,
		"a/../b":     true,
		"a/../../b":  false,
	}
	for value, ok := range relTests {
		t.Run("relpath/"+value, func(t *testing.T) {
			if err := validateRelPath("f", value); (err == nil) != ok {
				t.Errorf("validateRelPath(%q) = %v, want ok=%v", value, err, ok)
			}
		})
	}

	componentTests := map[string]bool{
		"tool":    true,
		".hidden": true,
		"":        false,
		".":       false,
		"..":      false,
		"a/b":     false,
	}
	for value, ok := range componentTests {
		t.Run("component/"+value, func(t *testing.T) {
			if err := validateComponent("f", value); (err == nil) != ok {
				t.Errorf("validateComponent(%q) = %v, want ok=%v", value, err, ok)
			}
		})
	}
}

// TestValidateDigestRejectsAMangledPin pins the digest shape, so a truncated or
// re-cased pin fails at construction rather than after a large download.
func TestValidateDigestRejectsAMangledPin(t *testing.T) {
	tests := map[string]bool{
		sixtyFourHexChars:                  true,
		strings.Repeat("f", 64):            true,
		"":                                 false,
		sixtyFourHexChars[:63]:             false,
		sixtyFourHexChars + "a":            false,
		strings.Repeat("z", 64):            false,
		strings.ToUpper(sixtyFourHexChars): false,
		" " + sixtyFourHexChars[:63]:       false,
		sixtyFourHexChars[:62] + "\n\n":    false,
	}
	for digest, ok := range tests {
		t.Run(strings.ReplaceAll(digest, "\n", "\\n"), func(t *testing.T) {
			if err := validateDigest(digest); (err == nil) != ok {
				t.Errorf("validateDigest(%q) = %v, want ok=%v", digest, err, ok)
			}
		})
	}
}
