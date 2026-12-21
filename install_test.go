package install_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runInstall runs install.sh with the client role and --no-doctor against a
// throwaway HOME, so no systemd units or real configuration are touched.
func runInstall(t *testing.T, home string, args ...string) (string, error) {
	t.Helper()
	return runInstallRole(t, home, os.Getenv("PATH"), "--client", args...)
}

// runInstallRole runs install.sh with the given role, PATH and --no-doctor
// against a throwaway HOME.
func runInstallRole(t *testing.T, home, path, role string, args ...string) (string, error) {
	t.Helper()
	full := append([]string{"install.sh", role, "--no-doctor", "--bin-dir", filepath.Join(home, "bin")}, args...)
	cmd := exec.Command("sh", full...)
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + path,
		"TMPDIR=" + t.TempDir(),
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// pathWithoutSystemd returns PATH prefixed with a systemctl stub that always
// fails, so the runner role skips installing systemd units.
func pathWithoutSystemd(t *testing.T) string {
	t.Helper()
	stubs := t.TempDir()
	if err := os.WriteFile(filepath.Join(stubs, "systemctl"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return stubs + string(os.PathListSeparator) + os.Getenv("PATH")
}

func buildBinary(t *testing.T) string {
	t.Helper()
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	bin := filepath.Join(t.TempDir(), "agent-jobs")
	cmd := exec.Command(gobin, "build", "-o", bin, "./cmd/agent-jobs")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func writeFile(t *testing.T, name, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertNotInstalled(t *testing.T, home string) {
	t.Helper()
	for _, path := range []string{
		filepath.Join(home, "bin", "agent-jobs"),
		filepath.Join(home, ".config", "agent-jobs"),
	} {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s exists after a failed install", path)
		}
	}
}

func TestInstallBinaryRejected(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not on PATH")
	}
	dir := t.TempDir()
	junk := writeFile(t, "junk", "this is not a binary\n", 0o644)
	junkExec := writeFile(t, "junk-exec", "\x7fELF\x00garbage", 0o755)
	empty := writeFile(t, "empty", "", 0o755)
	impostor := writeFile(t, "impostor", "#!/bin/sh\necho hello\n", 0o755)
	missing := filepath.Join(dir, "missing")

	tests := []struct {
		name string
		args []string
		want string
	}{
		{"junk file", []string{"--binary", junk}, junk + " does not run on this machine"},
		{"junk executable", []string{"--binary", junkExec}, junkExec + " "},
		{"empty executable", []string{"--binary", empty}, empty + " is not an agent-jobs binary"},
		{"other program", []string{"--binary", impostor}, impostor + " is not an agent-jobs binary"},
		{"directory", []string{"--binary", dir}, dir + " is a directory, not a binary"},
		{"missing file", []string{"--binary", missing}, "no such file: " + missing},
		{"not a regular file", []string{"--binary", os.DevNull}, os.DevNull + " is not a regular file"},
		{"binary with download", []string{"--binary", junk, "--download"}, "--binary and --download cannot be combined"},
		{"download with binary", []string{"--download", "--binary", junk}, "--download and --binary cannot be combined"},
		{"binary with from-source", []string{"--binary", junk, "--from-source"}, "--binary and --from-source cannot be combined"},
		{"download with from-source", []string{"--download", "--from-source"}, "--download and --from-source cannot be combined"},
		{"binary twice", []string{"--binary", junk, "--binary", empty}, "--binary given more than once"},
		{"binary with version", []string{"--binary", junk, "--version", "v1.0.0"}, "--version only applies to downloads and cannot be combined with --binary"},
		{"from-source with version", []string{"--version", "v1.0.0", "--from-source"}, "--version only applies to downloads and cannot be combined with --from-source"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			out, err := runInstall(t, home, tt.args...)
			if err == nil {
				t.Fatalf("install succeeded, want failure\n%s", out)
			}
			if !strings.Contains(out, "install.sh: "+tt.want) {
				t.Errorf("output does not contain %q:\n%s", tt.want, out)
			}
			assertNotInstalled(t, home)
		})
	}
}

func TestInstallBinaryValid(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not on PATH")
	}
	bin := buildBinary(t)
	home := t.TempDir()
	out, err := runInstall(t, home, "--binary", bin, "--binary", bin, "--host", "runner-host")
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	installed := filepath.Join(home, "bin", "agent-jobs")
	got, err := exec.Command(installed, "version").Output()
	if err != nil || !strings.HasPrefix(string(got), "agent-jobs ") {
		t.Fatalf("installed binary: %v %q", err, got)
	}
	cfg, err := os.ReadFile(filepath.Join(home, ".config", "agent-jobs", "client.toml"))
	if err != nil || string(cfg) != "host = \"runner-host\"\n" {
		t.Fatalf("client.toml: %v %q", err, cfg)
	}
}

func TestInstallRunnerPrivateConfigDirs(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not on PATH")
	}
	bin := buildBinary(t)
	tests := []struct {
		name    string
		prepare func(t *testing.T, configDir string)
	}{
		{"fresh", func(*testing.T, string) {}},
		{"existing loose dirs", func(t *testing.T, configDir string) {
			engines := filepath.Join(configDir, "engines")
			if err := os.MkdirAll(engines, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{configDir, engines} {
				if err := os.Chmod(d, 0o775); err != nil {
					t.Fatal(err)
				}
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			configDir := filepath.Join(home, ".config", "agent-jobs")
			tt.prepare(t, configDir)
			out, err := runInstallRole(t, home, pathWithoutSystemd(t), "--runner", "--binary", bin)
			if err != nil {
				t.Fatalf("install failed: %v\n%s", err, out)
			}
			for _, d := range []string{configDir, filepath.Join(configDir, "engines")} {
				st, err := os.Stat(d)
				if err != nil {
					t.Fatal(err)
				}
				if got := st.Mode().Perm(); got != 0o700 {
					t.Errorf("%s has mode %o, want 700", d, got)
				}
			}
			if _, err := os.Stat(filepath.Join(home, ".config", "systemd")); err == nil {
				t.Error("systemd units written although systemd is unavailable")
			}
		})
	}
}
