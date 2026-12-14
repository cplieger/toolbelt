package toolbelt

import "path/filepath"

// The managed layout under a tools dir, defined once: New creates every one
// and pins the stored mode of each it creates, an installer re-creates one
// that went missing, the probe resolves through bin/, and VerifyRootIntegrity
// audits the whole set — a second spelling drifts.

// binDir is the single directory published on PATH.
func binDir(toolsDir string) string { return filepath.Join(toolsDir, "bin") }

// optDir holds one versioned tree per tool.
func optDir(toolsDir string) string { return filepath.Join(toolsDir, "opt") }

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
