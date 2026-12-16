package transport

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The generated remote command is plain POSIX sh, so it can be executed
// locally to prove that masks for absent paths do not abort bwrap and that
// existing credential directories really are hidden.
func TestRemoteCommandRunsWithAbsentAndPresentMasks(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap not installed")
	}
	// Not under /tmp: the sandbox replaces /tmp with an empty tmpfs.
	base, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	home, err := os.MkdirTemp(base, ".lnta-masktest-")
	if err != nil {
		t.Skip("home not writable")
	}
	defer os.RemoveAll(home)
	if err := os.MkdirAll(filepath.Join(home, ".aws"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".aws", "credentials"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	e, _ := NewSSHExecutor("tester@example.com", "run", ".")
	e.fingerprint = &RemoteFingerprint{HasBwrap: true, Home: home}
	probe := exec.Command("bwrap", "--ro-bind", "/", "/", "--dev", "/dev", "--unshare-user", "true")
	if err := probe.Run(); err != nil {
		t.Skipf("bwrap unusable here: %v", err)
	}
	// "." is what the CLI passes; it must resolve to the remote home.
	command, err := e.buildRemoteCommand("test ! -e "+home+"/.aws/credentials && echo masked", ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/sh", "-c", command).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "masked") {
		t.Fatalf("remote command failed: %v\n%s", err, out)
	}
}
