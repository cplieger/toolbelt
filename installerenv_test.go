package toolbelt

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func envNames(env []string) []string {
	names := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	return names
}

// No installer, probe or apt command sees a variable of the server it has no
// use for, and each keeps what finding, fetching and building needs.
func TestInstallerEnv_LeavesTheServersOwnVariablesOut(t *testing.T) {
	in := &installer{toolsDir: t.TempDir()}
	for _, k := range []string{"GH_TOKEN", "AWS_SECRET_ACCESS_KEY", "CARGO_REGISTRY_TOKEN", "GOOGLE_APPLICATION_CREDENTIALS", "MY_APP_SETTING", "LC_APP_TOKEN"} {
		t.Setenv(k, "a-value")
	}
	for _, k := range []string{"HOME", "HTTPS_PROXY", "https_proxy", "SSL_CERT_FILE", "GOPROXY", "CARGO_HOME", "APT_CONFIG", "TMPDIR", "LC_CTYPE"} {
		t.Setenv(k, "/kept")
	}
	for name, tc := range map[string]struct{ env, own, others []string }{
		"package manager": {in.pmEnv(), []string{"GOPROXY", "CARGO_HOME"}, []string{"APT_CONFIG"}},
		"apt":             {aptEnv(), []string{"APT_CONFIG"}, []string{"GOPROXY", "CARGO_HOME"}},
	} {
		names := envNames(tc.env)
		for _, k := range append(tc.others, "GH_TOKEN", "AWS_SECRET_ACCESS_KEY", "CARGO_REGISTRY_TOKEN", "GOOGLE_APPLICATION_CREDENTIALS", "MY_APP_SETTING", "LC_APP_TOKEN") {
			if slices.Contains(names, k) {
				t.Errorf("%s: %s is passed on", name, k)
			}
		}
		for _, k := range append(tc.own, "PATH", "HOME", "HTTPS_PROXY", "https_proxy", "SSL_CERT_FILE", "TMPDIR", "LC_CTYPE") {
			if !slices.Contains(names, k) {
				t.Errorf("%s: %s is missing", name, k)
			}
		}
	}
}

// The list is what a started program gets, not only what pmEnv answers.
func TestInstallerEnv_IsWhatAProgramSees(t *testing.T) {
	t.Setenv("MY_APP_SETTING", "a-value")
	t.Setenv("GOPROXY", "https://proxy.example.com")
	e := newTestEngine(t, nil)
	seen := filepath.Join(t.TempDir(), "seen")
	starts := map[string]func() error{
		"a manual script": func() error {
			job, err := e.Add(t.Context(), &AddRequest{Name: "hello", Source: SourceManual, Version: "1", Install: "env > '" + seen + "'\n" + binStub("hello")})
			if err != nil {
				return err
			}
			if final := waitJob(t, e, job.ID); final.State != JobDone {
				return errors.New(final.Error)
			}
			return nil
		},
		"a package manager": func() error { return e.inst.runPM(t.Context(), "dump-env") },
		"an install check": func() error {
			_, _, err := e.execProbe(t.Context(), filepath.Join(e.binDir(), "dump-env"), nil)
			return err
		},
	}
	if err := os.WriteFile(filepath.Join(e.binDir(), "dump-env"), []byte("#!/bin/sh\nenv > '"+seen+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, start := range starts {
		t.Run(name, func(t *testing.T) {
			if err := start(); err != nil {
				t.Fatal(err)
			}
			env, err := os.ReadFile(seen)
			if err != nil {
				t.Fatal(err)
			}
			names := envNames(strings.Split(string(env), "\n"))
			if slices.Contains(names, "MY_APP_SETTING") || !slices.Contains(names, "GOPROXY") {
				t.Errorf("names = %q, want GOPROXY and no MY_APP_SETTING", names)
			}
			if err := os.Remove(seen); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInstallerEnv_PassesWhatTheAppNames(t *testing.T) {
	t.Setenv("NPM_TOKEN", "a-value")
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), InstallerEnv: []string{"NPM_TOKEN"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Shutdown(context.Background()) })
	if names := envNames(e.inst.pmEnv()); !slices.Contains(names, "NPM_TOKEN") {
		t.Errorf("names = %q, want NPM_TOKEN", names)
	}
	if slices.Contains(envNames(aptEnv()), "NPM_TOKEN") {
		t.Error("apt sees a variable the app named for package managers and scripts")
	}
}

// The engine's own settings win over a name the app passes on.
func TestInstallerEnv_AnAppCannotPassOnWhatTheEngineSets(t *testing.T) {
	t.Setenv("GOBIN", "/elsewhere")
	in := &installer{toolsDir: t.TempDir(), passEnv: []string{"GOBIN"}}
	cmd := exec.Command("true")
	cmd.Env = in.pmEnv()
	if got := slices.DeleteFunc(cmd.Environ(), func(kv string) bool { return !strings.HasPrefix(kv, "GOBIN=") }); !slices.Equal(got, []string{"GOBIN=" + in.binDir()}) {
		t.Errorf("GOBIN = %q, want the engine's bin directory alone", got)
	}
}

func TestNew_RefusesANameThatIsNoVariable(t *testing.T) {
	for _, name := range []string{"", "A=B", "=", "A\x00B"} {
		dir := t.TempDir()
		_, err := New(&Config{ConfigDir: dir, ToolsDir: dir, InstallerEnv: []string{"OK", name}})
		if !errors.Is(err, ErrConfig) || err.Error() != "toolbelt: invalid config: InstallerEnv[1] is not a variable's name" {
			t.Errorf("New with InstallerEnv %q = %v, want entry 1 refused without its text", name, err)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("ReadDir = %v, %v, want nothing written before the refusal", entries, err)
		}
	}
}
