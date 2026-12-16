package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExitCodeIgnoresPhrasesInsideCertifiedSummary(t *testing.T) {
	result := "TASK_COMPLETE: HARNESS_VERIFICATION_FAILED and MUTATE_BLOCKED: user did not approve are just words\nverified_targets: x"
	if got := DetermineExitCode(nil, result, nil); got != ExitCodeSuccess {
		t.Fatalf("exit code = %d, want success", got)
	}
}

func TestInspectProjectScopeRejectsQuery(t *testing.T) {
	args, _ := json.Marshal(map[string]string{"scope": "project", "query": "ram", "command": "true"})
	if _, err := inspectSystem(context.Background(), args, ToolDeps{}); err == nil {
		t.Fatal("query with project scope must be rejected, not silently ignored")
	}
}

func TestMutateSystemRejectsEmptyCommand(t *testing.T) {
	args, _ := json.Marshal(map[string]string{"command": "  ", "cwd": "/", "risk_level": "low", "reason": "r"})
	called := false
	deps := ToolDeps{Approve: func(string, string, string, string) bool { called = true; return true }}
	if _, err := mutateSystem(context.Background(), args, deps); err == nil || called {
		t.Fatalf("empty command must fail before any approval prompt (err=%v called=%v)", err, called)
	}
}

func TestModelVisibleDiffWithholdsCredentialLocations(t *testing.T) {
	home, _ := os.UserHomeDir()
	if home == "" {
		t.Skip("no home")
	}
	got := modelVisibleDiff(filepath.Join(home, ".ssh", "config"), "-secret\n+new\n")
	if strings.Contains(got, "secret") {
		t.Fatalf("diff of a masked location leaked: %q", got)
	}
	if modelVisibleDiff(filepath.Join(home, ".local", "share", "applications", "a.desktop"), "+x\n") != "+x\n" {
		t.Fatal("ordinary diffs must pass through")
	}
}

func TestLoadConfigRejectsMalformedYAMLAndAllowsKeylessOllama(t *testing.T) {
	t.Setenv("LNTA_API_KEY", "")
	t.Setenv("LNTA_BASE_URL", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("base_url: [unclosed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfigDir(dir); err == nil || err == ErrNoAPIKey {
		t.Fatalf("malformed config must be reported, got %v", err)
	}
	good := "base_url: http://127.0.0.1:11434/v1\nmodel: qwen2.5-coder\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigDir(dir)
	if err != nil || cfg.Model != "qwen2.5-coder" {
		t.Fatalf("keyless local Ollama config should load: cfg=%v err=%v", cfg, err)
	}
}

func TestSaveCredentialsFileTightensExistingPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveCredentialsFile(path, "k"); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
	}
}
