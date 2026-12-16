package main

import (
	"strings"
	"testing"

	"github.com/sm-me-dev/lnta/internal/packs"
)

func TestRenderResultDoesNotCertifyUnverifiedOrBlockedOutcomes(t *testing.T) {
	pack := packs.Pack{VerifyCmd: "true"}
	for _, tc := range []struct {
		result string
		status string
	}{
		{"TASK_COMPLETE_UNVERIFIED: findings\nverification_status: NOT_REQUIRED", "COMPLETED — NOT VERIFIED"},
		{"INSPECT_BLOCKED: unsafe project entry", "BLOCKED"},
	} {
		rendered := renderResult(tc.result, "run-test", pack)
		if !strings.Contains(rendered, tc.status) {
			t.Errorf("rendered result missing %q: %s", tc.status, rendered)
		}
		if strings.Contains(rendered, "verification gate passed") {
			t.Errorf("rendered result falsely claims verification passed: %s", rendered)
		}
	}
}

func TestRenderResultSanitizesPackVerificationCommand(t *testing.T) {
	pack := packs.Pack{VerifyCmd: "printf '\x1b[31mred\x1b[0m'"}
	got := renderResult("TASK_COMPLETE: done\nverified_targets: /tmp/safe", "run-test", pack)
	if strings.Contains(got, "\x1b[31m") || strings.Contains(got, "\x1b[0m") {
		t.Fatalf("verification receipt contains raw terminal control sequences: %q", got)
	}
}

func TestResultSummaryForDisplayKeepsSummaryAndHidesInternalReceiptFields(t *testing.T) {
	got := resultSummaryForDisplay("TASK_COMPLETE: Top findings\n\n- First detail\n- Second detail\nverified_targets: /tmp/result\nverification_notes: internal verifier output")
	if got != "Top findings\n\n- First detail\n- Second detail" {
		t.Fatalf("display summary = %q", got)
	}
}

func TestNextRunIDIsUniqueWithinChatSession(t *testing.T) {
	first := nextRunID()
	second := nextRunID()
	if first == second || !strings.HasPrefix(first, "run-") || !strings.HasPrefix(second, "run-") {
		t.Fatalf("run ids are not unique: %q, %q", first, second)
	}
}
