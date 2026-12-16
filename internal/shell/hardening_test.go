package shell

import (
	"strings"
	"testing"
)

func TestBashHookDoesNotUseBashCommand(t *testing.T) {
	script, err := GenerateInitScript("bash", "test")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "${BASH_COMMAND}") {
		t.Fatal("BASH_COMMAND inside PROMPT_COMMAND is the hook itself, not the user's command")
	}
	if !strings.Contains(script, `PROMPT_COMMAND="_lnta_prompt_command; `) {
		t.Fatal("hook must run first so $? is the user's command status")
	}
}
