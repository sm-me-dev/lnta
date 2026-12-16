package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoteRollbackFailureKeepsSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	runID := "run-remote-fail"
	remoteDir := filepath.Join(snapshotDir(runID), "remote_tester@example.com_22")
	if err := os.MkdirAll(remoteDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"run_id":"run-remote-fail","remote_host":"tester@example.com:22","entries":[{"path":"/etc/x","backup":"backup-1.bin"}]}`
	if err := os.WriteFile(filepath.Join(remoteDir, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteDir, "backup-1.bin"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RollbackRun(runID); err == nil {
		t.Fatal("a failed remote restore must be reported")
	}
	if _, err := os.Stat(filepath.Join(remoteDir, "backup-1.bin")); err != nil {
		t.Fatalf("backup was destroyed after a failed restore: %v", err)
	}
}
