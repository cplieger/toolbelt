package toolbelt

import "path/filepath"

// The managed layout under a tools dir, defined once: New creates every one,
// an installer re-creates one that went missing, the probe resolves through
// bin/, and New refuses one that leads out — a second spelling drifts.

// binDir is the single directory published on PATH.
func binDir(toolsDir string) string { return filepath.Join(toolsDir, "bin") }

// optDir holds one versioned tree per tool.
func optDir(toolsDir string) string { return filepath.Join(toolsDir, "opt") }

// ownDirName names the folder of the app's own tools (Config.Own), laid out as
// opt/ is.
const ownDirName = "own"

func ownDir(toolsDir string) string { return filepath.Join(toolsDir, ownDirName) }

// pinVersions is where the pin package keeps the versions of name.
func pinVersions(toolsDir, name string) string { return filepath.Join(toolsDir, name+"-versions") }

// npmDir is the npm prefix; npmBinDir is the bin dir npm writes under it.
func npmDir(toolsDir string) string    { return filepath.Join(toolsDir, "npm") }
func npmBinDir(toolsDir string) string { return filepath.Join(npmDir(toolsDir), "bin") }

func npmLibDir(toolsDir string) string { return filepath.Join(npmDir(toolsDir), "lib") }

// npmModulesDir is where npm's global install under the prefix puts each
// package (https://docs.npmjs.com/cli/v11/configuring-npm/folders).
func npmModulesDir(toolsDir string) string {
	return filepath.Join(npmLibDir(toolsDir), "node_modules")
}

// pythonDir is uv's tool root; pythonBinDir is the launcher dir under it.
func pythonDir(toolsDir string) string    { return filepath.Join(toolsDir, "python") }
func pythonBinDir(toolsDir string) string { return filepath.Join(pythonDir(toolsDir), "bin") }

// pythonToolDir holds one uv venv per pip: tool (UV_TOOL_DIR).
func pythonToolDir(toolsDir string) string { return filepath.Join(pythonDir(toolsDir), "tools") }

// pythonInterpreterDir holds the uv-managed CPython builds every pip: venv
// links to (UV_PYTHON_INSTALL_DIR).
func pythonInterpreterDir(toolsDir string) string {
	return filepath.Join(pythonDir(toolsDir), "interpreters")
}

// managedDirs is every directory the engine owns, in audit order.
func managedDirs(toolsDir string) []string {
	return []string{
		binDir(toolsDir),
		optDir(toolsDir),
		ownDir(toolsDir),
		npmDir(toolsDir),
		npmBinDir(toolsDir),
		npmLibDir(toolsDir),
		npmModulesDir(toolsDir),
		pythonDir(toolsDir),
		pythonBinDir(toolsDir),
		pythonToolDir(toolsDir),
		pythonInterpreterDir(toolsDir),
	}
}
