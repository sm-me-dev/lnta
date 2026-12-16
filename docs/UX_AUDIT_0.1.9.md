# LNTA terminal UX audit for v0.1.9

Audit date: 2026-12-16. The v0.1.8 binary was built from this checkout and run with an isolated home directory. No API credentials, Ollama daemon, or interactive model endpoint were available, so model-driven approval and success receipts could not be exercised end to end.

## Ranked findings

| Rank | Severity | Surface and evidence | User impact | Resolution |
|---|---|---|---|---|
| 1 | Medium | First run, `cmd/lnta/main.go:runPrompt`: `lnta status` printed `[Pack: general-diagnostics] • [Planning]` before reporting `no LLM API key configured: run 'lnta setup' or set LNTA_API_KEY`. | Setup error was actionable, but the preceding progress line implied execution had started. | Fixed: defer the status line until configuration and client construction succeed. |
| 2 | Medium | Agent loop, `internal/agent/orchestrator.go:runLoop`: default hard limit was 8 provider/tool rounds; limit was not configurable. Repeated related inspections can consume a full model round each. | Tasks requiring recovery or verification could stop at the round cap; each serial inspect round adds provider latency. | Fixed: default is 12; `max_turns` is configurable from 1 to 24. Agent instructions now batch related bounded read-only checks and avoid redundant inspection. Interactive terminals see request counts and response durations. The independent 32,000 cumulative-token budget remains a hard stop. |
| 3 | Medium | Root help, `cmd/lnta/main.go:rootCmd`: command examples and safety modes were listed, but exit codes 0–6 were absent. | CI users had no in-CLI explanation for script outcomes. | Fixed: added the stable exit-code map and first-run next steps to root help. |
| 4 | Medium | Time Machine, `cmd/lnta/main.go:sessionsCmd` and `internal/ui/timemachine.go`: browsing requires a controlling TTY; headless invocation returned `could not open a new TTY: open /dev/tty: no such device or address`. | The limitation is visible but the error does not state that this interface is interactive or suggest a non-interactive alternative. | Deferred: replacing the TUI with a non-interactive command surface changes scope. `lnta undo <run_id>` remains available. |
| 5 | Medium | `internal/ui/renderer.go:VerificationReceipt`: receipt includes status, the real run ID, changed paths and verification command/exit code; width is not used to reflow long paths or commands. | Long values may exceed 60 columns; narrow terminal receipt was not driven against a real run. | Deferred: width-aware formatting needs a rendering API that receives terminal width; preserve existing receipt output pending a separate compatibility change. |
| 6 | Low | Chat, `cmd/lnta/main.go:runChat` and `internal/ui/chat_prompt.go`: editable text input and up/down in-session history exist. Built-ins include `/help`, `/undo`, `/packs`, `/reset`, `/exit`; there is no `/history`, slash completion, or active mode/target status line. | Prompt history is recalled sequentially and cannot be searched. | Fixed `/help` discoverability; history search and slash completion deferred because they require a new input interaction model. |
| 7 | Low | Approval, `cmd/lnta/main.go:approveMutation` and `internal/shell/tty.go:ConfirmWithTTY`: description carries target, exact command, cwd and sanitized reason; huh confirmation says “Run it” / “Deny”, default is false, and no-TTY errors fail closed. Challenge approval is required for critical destructive risks. | Risk classification and backup/undo summary are not consistently surfaced in the short confirmation prompt; very long descriptions depend on huh's terminal rendering. | Deferred: this area is security-sensitive and needs a dedicated approval-flow design plus real TTY review at 60 and 200 columns. No approval behavior changed. |
| 8 | Low | Portability, `internal/ui/renderer.go:EnforceColorProfile`: `NO_COLOR` and `TERM=dumb` disable Lipgloss color. `runPrompt` skips status output for `--json` and `--command-only`. | Static behavior is correct for these controls; no real color matrix or screen-reader session was available. | No code change. See verification scope below. |
| 9 | Low | Discoverability and machine interface: Cobra provides bash/zsh/fish completion; no generated man page command was found. JSON mode emits `RunSummary` to stdout and Cobra errors to stderr; startup errors can occur before a summary exists. | Completion is available; JSON error shape and manual documentation need clearer stability guarantees. | Deferred: changing machine output schema is a compatibility decision. |

## Captured first-run transcript

Before, with `TERM=dumb`, `NO_COLOR=1`, no config/API key, and an isolated `HOME`:

```text
[Pack: general-diagnostics] • [Planning]

no LLM API key configured: run 'lnta setup' or set LNTA_API_KEY
```

After the fix, the same invocation prints only the actionable error; the rebuilt binary was checked with the same environment.

## Interactive transcripts

Chat PTY, entered `/help` and `/exit` (no model call):

```text
LNTA interactive chat. Type your prompt, or 'exit'/'quit' to leave.
Commands: /help | /undo <run_id> | /packs | /reset | /exit
Chat commands:
  /help          Show this help
  /undo <run_id> Restore the snapshot from a run
  /packs         List available instruction packs
  /reset         Clear conversation context
  /exit          Leave chat (Ctrl+C also cancels the current prompt)
Use Up/Down to recall prompts from this session.
goodbye.
```

Time Machine PTY with an isolated home and no saved runs, then `q`:

```text
No runs found
Run 'lnta <prompt>' to create some runs first.
Goodbye!
```

The original no-TTY Time Machine transcript was `could not open a new TTY: open /dev/tty: no such device or address` (exit 1). The PTY version displays the empty-state instruction and exits cleanly.

## Coverage and limits

- Ran `lnta --help`, `lnta completion --help`, a no-key one-shot prompt, and `lnta sessions` both without a controlling TTY and in a PTY. Drove the chat `/help` and `/exit` commands in a PTY.
- Source-reviewed chat input/history, receipt contents, approval fields/defaults, sanitizer use, color handling, and exit-code mapping.
- The local environment had no model key or Ollama endpoint, so no successful run, model stream, actual mutation approval, real receipt, or model-backed chat turn could be recorded. The approval dialog was source-reviewed but not approved or denied through a live mutation flow; approval remains human-only. TUI resize/filter/rollback flows were not driven in a PTY.
- A real shell may support display widths and color profiles beyond the static source review. No claims are made for locale encoding or screen-reader behavior without an interactive terminal session.
