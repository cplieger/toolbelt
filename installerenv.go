package toolbelt

import (
	"os"
	"slices"
	"strings"
)

// installerVars are the variables of this process every command the engine
// starts for a tool sees: what finding a program, a home, a proxy, a
// certificate or a package manager's own folders and registries needs. A name
// is added here when a tool fails without it, never as a prefix: CARGO_ would
// take in CARGO_REGISTRY_TOKEN, and GO GOOGLE_APPLICATION_CREDENTIALS.
var installerVars = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TZ", "TERM", "LANG", "LANGUAGE",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE",
	"GOPROXY", "GOSUMDB", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOFLAGS", "GOTOOLCHAIN", "GOCACHE", "GOMODCACHE", "CGO_ENABLED",
	"NPM_CONFIG_REGISTRY", "NPM_CONFIG_CACHE", "NPM_CONFIG_USERCONFIG", "npm_config_registry", "npm_config_cache", "npm_config_userconfig",
	"UV_CACHE_DIR", "UV_DEFAULT_INDEX", "UV_INDEX_URL", "UV_PYTHON_INSTALL_MIRROR", "PIP_INDEX_URL",
	"CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN",
}

// installerEnviron is the part of this process's environment that installerVars,
// a locale category or pass names.
func installerEnviron(pass []string) []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return !strings.HasPrefix(name, "LC_") && !slices.Contains(installerVars, name) && !slices.Contains(pass, name)
	})
}
