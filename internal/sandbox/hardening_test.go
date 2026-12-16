package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildLandlockConfigRootCwdStillDeniesSecrets(t *testing.T) {
	home := t.TempDir()
	ssh := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ssh, "id_ed25519"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := buildLandlockConfig("", "/", home, t.TempDir(), "true", nil)
	if err != nil {
		t.Skipf("config build unsupported here: %v", err)
	}
	for _, d := range cfg.RODirs {
		if d == "/" || d == "/proc" || d == "/run" || d == "/dev" {
			t.Fatalf("broad grant %q would expose secrets or process tables", d)
		}
		if pathWithin(ssh, d) && d != home {
			t.Fatalf("grant %q covers masked %q", d, ssh)
		}
	}
	for _, f := range cfg.ROFiles {
		if pathWithin(f, ssh) {
			t.Fatalf("file grant %q is inside masked dir", f)
		}
	}
}

func TestDenyWithResolvedIncludesSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "dotfiles-ssh")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, ".ssh")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	deny := map[string]bool{}
	denyWithResolved(deny, link)
	resolved, _ := filepath.EvalSymlinks(link)
	if !deny[link] || !deny[resolved] {
		t.Fatalf("deny = %v, want link and resolved target", deny)
	}
}

func TestProbeBwrapIgnoresProjectSymlinks(t *testing.T) {
	if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
		t.Skip("bwrap not installed")
	}
	if err := probeBwrap(); err != nil {
		t.Skipf("bwrap unusable here: %v", err)
	}
	dir := t.TempDir()
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	old, _ := os.Getwd()
	defer os.Chdir(old)
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	if err := probeBwrap(); err != nil {
		t.Fatalf("backend probe must not depend on cwd contents: %v", err)
	}
}
