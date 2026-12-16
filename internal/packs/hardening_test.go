package packs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRouterLoadsDocumentedUserPacksSubdirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "packs"), 0o700); err != nil {
		t.Fatal(err)
	}
	body := "---\nid: wireguard-vpn\nname: WireGuard\ntriggers: [wireguard]\nallowed_paths: []\nverification_required: false\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "packs", "wireguard.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := NewRouter(testEmbedFS, "testdata/*.md", dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.PackByID("wireguard-vpn") == nil {
		t.Fatal("pack in <config>/packs/ (the documented location) was not loaded")
	}
}

func TestFormatValidationResultsJSONIsValidJSON(t *testing.T) {
	results := []ValidationResult{{
		PackID: "p", Path: `/x/"quoted".md`, Valid: false,
		Issues: []ValidationIssue{{Severity: SeverityError, Field: "f", Message: `invalid glob "a[" with \ and "quotes"`}},
	}}
	out, err := FormatValidationResultsJSON(results)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []ValidationResult
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	if decoded[0].Issues[0].Message != results[0].Issues[0].Message {
		t.Fatalf("message corrupted: %q", decoded[0].Issues[0].Message)
	}
}

func TestStrictValidationTreatsWarningsAsFailures(t *testing.T) {
	warn := []ValidationResult{{Valid: true, Warnings: []ValidationIssue{{Severity: SeverityWarning}}}}
	if HasValidationFailures(warn, false) {
		t.Fatal("warnings must not fail non-strict validation")
	}
	if !HasValidationFailures(warn, true) {
		t.Fatal("warnings must fail strict validation")
	}
}
