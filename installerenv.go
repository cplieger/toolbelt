package toolbelt

import (
	"os"
	"slices"
	"strings"
)

// systemVars are the variables of this process every command the engine starts
// for a tool sees, apt included: what finding a program, a home, a proxy, a
// certificate or a language needs, and what the dynamic linker needs to start a
// program where the image relies on it. A name is added here or in installerVars
// when a tool fails without it, never as a prefix: CARGO_ would take in
// CARGO_REGISTRY_TOKEN, and LC_ any name an app begins with it.
var systemVars = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TZ", "TERM", "LANG", "LANGUAGE",
	"LC_ALL", "LC_CTYPE", "LC_COLLATE", "LC_MESSAGES", "LC_MONETARY", "LC_NUMERIC", "LC_TIME",
	"LC_ADDRESS", "LC_IDENTIFICATION", "LC_MEASUREMENT", "LC_NAME", "LC_PAPER", "LC_TELEPHONE",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE",
	"LD_LIBRARY_PATH", "LD_PRELOAD", "NSS_WRAPPER_PASSWD", "NSS_WRAPPER_GROUP",
}

// installerVars are what package managers, manual scripts and probes see too:
// the folders and registries of the package managers, whose addresses can hold
// a password apt has no use for.
var installerVars = []string{
	"GOPROXY", "GOSUMDB", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOINSECURE", "GOFLAGS", "GOTOOLCHAIN", "GOCACHE", "GOMODCACHE", "CGO_ENABLED", "CC", "CXX",
	"NPM_CONFIG_REGISTRY", "NPM_CONFIG_CACHE", "NPM_CONFIG_USERCONFIG", "NPM_CONFIG_CAFILE",
	"npm_config_registry", "npm_config_cache", "npm_config_userconfig", "npm_config_cafile",
	"UV_CACHE_DIR", "UV_DEFAULT_INDEX", "UV_INDEX", "UV_INDEX_URL", "UV_PYTHON_INSTALL_MIRROR", "PIP_INDEX_URL",
	"CARGO_HOME", "RUSTUP_HOME", "RUSTUP_TOOLCHAIN", "RUSTUP_DIST_SERVER", "RUSTUP_UPDATE_ROOT",
}

// environOf is the part of this process's environment systemVars and more name.
func environOf(more ...[]string) []string {
	names := slices.Concat(append(more, systemVars)...)
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return !slices.Contains(names, name)
	})
}
