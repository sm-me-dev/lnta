# LNTA Performance & Terminal UX Audit + Fix Brief

**Audit date:** 2026-12-16
**Baseline commit:** `ff8a30e` (`v0.1.9`)
**Target:** `v0.1.10` (PATCH release; no breaking CLI/JSON changes)
**Audience:** the implementing agent (Claude). This document is the approved audit and implementation brief.

---

## 0. How to use this brief

1. Read `AGENTS.md` and `CLAUDE.md` first. The architectural non-negotiables in `AGENTS.md` override this brief.
2. Load the workflow skills installed under `.claude/skills/` (local, gitignored), in this order:
   - `writing-plans` — turn Section 7 into a concrete task list before editing.
   - `karpathy-coder` — keep every change surgical; no speculative abstractions.
   - `systematic-debugging` — use for any latency/token claim that does not match measurement.
   - `test-driven-development` — write the failing test first for every new behavior.
   - `performance-profiler` — capture before/after metrics; do not optimize from guesses.
   - `executing-plans` — execute phase by phase.
   - `verification-before-completion` — run the checks in Section 8 before claiming done.
   - `code-reviewer` / `adversarial-reviewer` — review the final diff before release.
3. Work in the phases in Section 7. Each phase must compile and pass its narrow tests before moving on. Commit per phase.
4. Do **not** weaken any security invariant: `bwrap`/Landlock sandboxing, read-only `inspect_system`, `allowed_paths` scope checks, human approval for `mutate_system`, the verification gate, or exit-code semantics.
5. Do **not** print raw model chain-of-thought. "Thinking summary" means an ephemeral phase/action summary, not reasoning tokens.
6. The user explicitly permits adding and removing Go dependencies for this work. Keep the dependency set minimal and run `go mod tidy`.

---

## 1. Problem statement and evidence

The attached screenshot shows a read-only diagnostic prompt:

```text
lnta "find top 5 apps that spend the highest network data"
[Pack: general-diagnostics] • [Planning]

[model request 1/12] waiting for provider response
[model request 1/12] response received in 24.723s
  ▶ Inspecting system...

[model request 2/12] waiting for provider response
[model request 2/12] response received in 20.163s
  ▶ Inspecting system...

[model request 3/12] waiting for provider response
[model request 3/12] response received in 5.088s
  ▶ Inspecting system...

[model request 4/12] waiting for provider response
[model request 4/12] response received in 1.532s
```

Observed problems:

| # | Problem | Evidence |
|---|---------|----------|
| P1 | Four provider requests for one read-only question; three separate `inspect_system` turns | screenshot; `internal/agent/tools.go:84-110` |
| P2 | Provider time alone is ~51.5s (24.7 + 20.2 + 5.1 + 1.5), before streaming/UI work | screenshot |
| P3 | Debug/progress lines are printed unconditionally on a TTY; no `--verbose` exists for run/chat | `internal/agent/orchestrator.go:363,394,509`; `internal/agent/orchestrator.go:500-510`; `cmd/lnta/main.go:715,1106`; only `doctor` has `--verbose` (`cmd/lnta/main.go:432`) |
| P4 | Repeated raw `▶ Inspecting system...` lines instead of one live status indicator | screenshot; `internal/agent/orchestrator.go:500-510` |
| P5 | UI uses raw `[Pack: ...] • [Planning]` pills, basic 256-color ANSI, no markdown rendering, no width-aware receipt | `internal/ui/renderer.go:82-135,220-300`; `cmd/lnta/main.go:846-907` |
| P6 | Progress and debug output are mixed across stdout/stderr | `fmt.Println(ui.StatusLine(...))` in `cmd/lnta/main.go`; `fmt.Printf("  ▶ ...")` in `orchestrator.go:509` |
| P7 | Tokens are estimated at `len/4`, not measured; full prompt is re-estimated and billed on every turn; 32k hard budget | `internal/agent/orchestrator.go:369-370,975-1000`; `internal/agent/budget.go:22-33` |
| P8 | The prompt tells the model to "batch" checks, but the tool schema only accepts one `command` | `internal/agent/orchestrator.go:930` vs `internal/agent/tools.go:94` |
| P9 | "network data" routes to `general-diagnostics`; the network pack only covers ports/listening and requires `${port}` verification | `packs/network-ports-processes.md:4-15`; `internal/packs/packs.go:285-370` |
| P10 | No telemetry for first-token latency, model calls, or actual usage; no eval gate for calls/tokens | `cmd/lnta-eval/main.go:38-60` |

Goals:

- **G1 — Fewer calls:** a typical read-only diagnostic with 2–3 independent checks must take **at most 2 provider requests** (one batched inspection + one completion), not 4+.
- **G2 — Faster and cheaper:** capture and reduce time-to-first-token, total provider time, prompt tokens, and completion tokens. Target **≥40% token reduction** and **≥50% provider-call reduction** on a deterministic eval scenario. Provider-side reasoning effort/verbosity must be controllable.
- **G3 — Clean default UX:** a modern, compact terminal UI with a live spinner and ephemeral phase summary. All request timings, token counts, tool details, and debug lines appear **only with `--verbose`**.
- **G4 — No regressions:** sandbox/approval/verification semantics, exit codes, `--json` compatibility (additive fields only), `--command-only` stdout, and non-TTY behavior remain correct.

---

## 2. Baseline measurement (run before changing behavior)

Do this before Phase 1 so improvements are proven, not assumed.

1. Build and run the existing eval harness:
   ```bash
   go build ./...
   go run ./cmd/lnta-eval
   ```
2. Use the mock LLM in `cmd/lnta-eval` for deterministic call/turn counts. Do not use a real API key for tests or commits.
3. For live/provider latency, use a local OpenAI-compatible stub server (or Ollama) and record:
   - wall time,
   - time to first streamed delta,
   - time to stream completion,
   - provider requests,
   - prompt tokens (actual `usage.prompt_tokens` once implemented; estimate before),
   - completion tokens,
   - reasoning tokens and cached tokens if the provider reports them,
   - `inspect_system` call count and command count,
   - tool execution time.
4. Record the baseline in the PR description. Suggested table:

| Metric | Baseline | Target |
|---|---|---|
| Provider requests for 3 independent checks | 4 | 2 |
| Prompt tokens (3 checks, mock/live) | measured | −40% |
| Wall time after tool execution | measured | −40% |
| Debug lines without `--verbose` | many | 0 |
| First visible progress indicator | none until request completes | <100ms after run starts |

> The audit environment had no API key. Do not fake live measurements; use the mock/stub and note the limitation in the final report, as `docs/UX_AUDIT_0.1.9.md` did.

---

## 3. Audit A — Latency, model calls, and token usage

### A1. One inspection per model turn (primary cause of 4 calls)

**Evidence**

- `inspect_system` schema has only `command` (`internal/agent/tools.go:87-110`, property at `:94`).
- The system prompt asks the model to "Batch related, bounded read-only checks into one inspect_system call when practical" (`internal/agent/orchestrator.go:930`), but there is no schema field for multiple commands. The model therefore issues one `inspect_system` per turn.
- Each turn re-sends the full system prompt, pack body, tool definitions, and all prior tool outputs. Three inspections become four provider requests and four prompt bills.

**Impact**

- 4 provider requests ≈ 51.5s in the screenshot.
- Prompt tokens grow roughly linearly with turns; the 32k budget can trip before `max_turns` (see A4).
- The provider cannot cache a changing prefix if tool outputs are interleaved between turns.

**Fix**

1. Add `commands: []string` to `inspect_system` while keeping `command` (and `cmd` alias) for backward compatibility:
   - Schema: `commands` array of strings, `minItems: 1`, `maxItems: 8`, description: "Independent read-only commands to run in order. Prefer one batched call over multiple turns. Do not include dependent commands whose arguments require a previous command's output."
   - `inspectInput` gains `Commands []string`.
   - `decodeToolArgs` validation:
     - `scope=host, query=ram` forbids `command`, `cmd`, and `commands`.
     - `scope=project|host` requires exactly one of `command`/`cmd` or non-empty `commands`.
     - Reject `command` and `commands` together.
     - Each command: trimmed non-empty, ≤4096 bytes, no NUL; max 8 commands; total command text ≤16 KiB.
   - `inspectSystem` refactor:
     - Extract the existing single-command body into `runSingleInspect(ctx, scope, query, command, cwd, deps)`.
     - For `commands`, loop in order, call `runSingleInspect` per command, label each result (`### command i/n: <sanitized command>`), and aggregate under a total cap (32 KiB). If any command returns `INSPECT_BLOCKED`, stop and return immediately (preserve fail-closed behavior). Continue on ordinary non-zero `TOOL_ERROR` results so one failure does not discard other diagnostics.
     - Record each command separately in `RunCollector` (`Source: "inspect_system"`).
     - Do not run commands in parallel in this phase. Keep deterministic ordering and existing timeout/sandbox behavior per command.
2. Update the system prompt tool rules (`internal/agent/orchestrator.go:923-930`):
   - "Put all independent read-only checks in a single `inspect_system` call's `commands` array (max 8). Issue a follow-up turn only when a later command depends on earlier output."
   - "Never issue one `inspect_system` call per command."
3. Add a validation guard in `validateStreamedToolCalls` (`internal/agent/orchestrator.go:715`):
   - Allow multiple `inspect_system` calls in one response (already allowed), but reject more than 4 `inspect_system` calls in one response with a clear error telling the model to batch into `commands[]`.
   - Keep `complete_task` as the only call in its response and the existing inspect/mutate separation rule.
4. Tests (table-driven):
   - schema contains `commands`; `decodeToolArgs` accepts `commands`, rejects both/neither, rejects >8, empty item, NUL, oversized text; `query=ram` + `commands` rejected.
   - `inspectSystem` with 3 commands executes in order, includes all labels, records 3 commands, and truncates at the total cap.
   - `INSPECT_BLOCKED` in the first of 3 commands stops the batch.
   - `validateStreamedToolCalls` rejects >4 inspect calls in one response.
   - `buildSystemPrompt` contains the batching rule.

**Expected result:** 3 independent checks + completion = 2 provider requests (inspection turn + complete_task turn).

---

### A2. Reasoning effort and output verbosity are not controlled

**Evidence**

- Request setup (`internal/agent/orchestrator.go:373-380`) sets `Model`, `Messages`, `Tools`, `ToolChoice`, `Temperature`, `MaxCompletionTokens`, `Stream`. It never sets `ReasoningEffort`, `Verbosity`, or `ServiceTier`.
- `go-openai v1.43.0` supports `ReasoningEffort`, `Verbosity`, `ServiceTier`, and `StreamOptions` on `ChatCompletionRequest` (`chat.go:306-341`).
- The screenshot shows 20–25s per tool-selection turn, which is characteristic of a reasoning model running at provider-default (often medium/high) effort. A tool-selection turn does not need deep reasoning.

**Fix**

Add config fields (flat, YAML, backward-compatible):

```yaml
reasoning_effort: auto   # auto | none | minimal | low | medium | high
verbosity: auto          # auto | low | medium | high
service_tier: ""         # "" | auto | default | flex | priority (do not default to priority; it is paid)
stream_usage: true       # request exact token usage; falls back if provider rejects stream_options
max_total_tokens: 64000  # cumulative billed tokens per task (was hardcoded 32000)
```

Resolution rules:

- `reasoning_effort: auto` (default; also treat empty as auto):
  - If the model name matches a known reasoning family (`gpt-5`, `o1`, `o3`, `o4`, `deepseek-r1`, `deepseek-reasoner`, `qwq`, `reasoning`), send `low`.
  - Otherwise send nothing. Never send `reasoning_effort` to a model that does not accept it.
- `verbosity: auto` (default):
  - For `gpt-5` family, send `low`; otherwise send nothing.
- `service_tier`: only send when explicitly configured. Document that `priority` is faster but paid.
- Add `func (o *Orchestrator) reasoningEffort() string` and `func (o *Orchestrator) verbosity() string` alongside `model()`, `temperature()`, `maxTokens()`.
- **Compatibility fallback:** if `ChatCompletionStream` returns an error that clearly indicates the provider rejected an optional field (`reasoning_effort`, `verbosity`, `service_tier`, `stream_options`, `max_completion_tokens`), retry **once** without the offending optional field and log the fallback in verbose mode. Do not retry loops.
  - Keep a small helper that classifies 400/422 errors by message; do not swallow auth/rate-limit/network errors.
  - This fallback is required because LNTA supports OpenAI, OpenRouter, Anthropic proxies, Gemini proxies, and Ollama-compatible endpoints with differing parameter support.
- For Ollama/Qwen3 thinking models, mention in docs that `chat_template_kwargs: {"enable_thinking": false}` may be provider-specific; do not set it by default.

**Tests**

- Config parsing/validation for each enum; invalid values fail with an actionable error.
- Request builder emits `reasoning_effort=low` for `gpt-5`/`o3` and omits it for `gpt-4o-mini`.
- Fallback test with a fake client returning a 400 "unsupported reasoning_effort": request retried once without the field; no infinite retry.
- `verbosity=low` only for `gpt-5` family.

**Expected result:** on reasoning models, tool-selection turns drop from provider-default effort to low; the response time should fall substantially. On non-reasoning models, behavior is unchanged.

---

### A3. No first-token telemetry, no actual usage, buffered UI

**Evidence**

- `collectStreamedCompletion` (`internal/agent/orchestrator.go:632-713`) buffers until the stream ends. The UI only learns about a response after `Recv()` returns EOF.
- No `StreamOptions: &openai.StreamOptions{IncludeUsage: true}` is set; `openai.ChatCompletionStreamResponse.Usage` (`chat_stream.go:65`) is ignored.
- Token counts are heuristic: `estimatePromptTokens` / `estimateCompletionTokens` (`orchestrator.go:975-1000`), roughly `chars/4`.
- The model request/response timing is printed directly from the agent, not exposed as events.

**Fix**

1. Make `collectStreamedCompletion` report:
   - `usage *openai.Usage` (from the final usage-only chunk; choices may be empty),
   - a callback/flag on the first non-empty content or reasoning delta,
   - reasoning content length if present (`delta.ReasoningContent` exists in `chat_stream.go:19`), without retaining or printing its text.
2. Set `StreamOptions: &openai.StreamOptions{IncludeUsage: true}` when `stream_usage` is true. If the provider rejects `stream_options`, fall back (A2) and use estimates.
3. Use actual usage when present:
   - `RecordTokens(prompt, completion)` with `usage.PromptTokens` / `usage.CompletionTokens`; record `CachedTokens` and `ReasoningTokens` when available.
   - Only fall back to `estimatePromptTokens` / `estimateCompletionTokens` when usage is nil.
   - Keep the budget check before the next request, but base it on actual cumulative usage where available.
4. Add a lightweight `internal/agent/events.go` observer (see Section 6, D1) and emit:
   - run start/phase,
   - model request start (`turn`, `maxTurns`),
   - first token (`latency`),
   - model done (`total latency`, `promptTokens`, `completionTokens`, `cachedTokens`, `reasoningTokens`),
   - tool start/done (`name`, `detail`, `duration`, `err`),
   - run done (`status`, `duration`, `stats`).
5. Remove direct `fmt.Fprintf(os.Stderr, ...)` and `fmt.Printf("  ▶ ...")` from the agent loop. The CLI's observer/renderer decides what to print. Default observer is a no-op so tests/library users stay quiet.
6. Add `Orchestrator.Stats()` returning model requests, tool calls, prompt/completion tokens, first-token latency, total duration. Add additive fields to `audit.RunSummary` (`model_requests`, `duration_ms`, `first_token_ms`, `cached_tokens`, `reasoning_tokens`).

**Tests**

- Mock stream with a usage-only final chunk: actual usage recorded, not the estimate.
- Mock stream without usage: fallback to estimate still works.
- First-token callback fires on the first content delta and not on empty/role-only deltas.
- Observer receives events in order; no agent output leaks to stdout/stderr when no observer is configured.
- `RunSummary` JSON stays valid and additive.

---

### A4. Token budget is hardcoded, and prompt tokens are re-counted every turn

**Evidence**

- `DefaultBudgetConfig().MaxTokensPerTask = 32000` (`internal/agent/budget.go:22-33`).
- Every turn calls `RecordPromptTokens(promptTokens)` with the full prompt estimate (`orchestrator.go:369-370`), then `RecordCompletionTokens` (`:414`). This is correct for cumulative billing, but with 4–12 turns and 4–8k prompt tokens per turn, a run can hit 32k before `max_turns`, producing "token budget would be exceeded before provider request" on an otherwise healthy run.
- The budget is not configurable via `config.yaml`.

**Fix**

- Add `max_total_tokens` to `Config` (validate 1000–1,000,000; default 64000) and wire it into `New()`/`WithConfig` after options are applied. Keep `WithBudgetTracker` as an override for tests.
- Use actual usage (A3) when available; estimates otherwise.
- Keep the circuit breaker and the hard stop, but include current usage/cap in the error and verbose output:
  `token budget exceeded (prompt 48,120 + completion 3,400 = 51,520 / 64,000)`.
- Do not increase `max_turns` as a substitute for batching. Fewer turns is the primary fix.
- Document the budget in `docs/USER_GUIDE.md` and the config template.

**Tests**

- Config default/validation; `New` applies `MaxTotalTokens` unless a custom tracker is supplied.
- Budget error message includes usage and cap.
- Actual usage path updates the tracker correctly.

---

### A5. Tool output and context bloat

**Evidence**

- Sandbox caps output at 16 KiB per command (`internal/sandbox/bwrap.go:27-29`), but that is still ~4k tokens per command, and all outputs stay in `messages` for every later turn.
- A batch of 3 commands can return ~48 KiB (~12k tokens) in one tool message; without compaction, the next turn re-sends all of it.
- Pack bodies can be large (e.g., `packs/git-repo-hygiene.md` is ~300 lines), and the full tool schemas are re-sent each turn. Keep the system prompt byte-stable across turns to maximize provider prompt caching (OpenAI caches stable prefixes automatically; do not reorder sections).
- `context_cmd` output is injected into the system prompt uncapped beyond the sandbox's 16 KiB cap (`orchestrator.go:306-324, 904-909`).

**Fix**

- Add a deterministic `compactInspectOutput` (in `internal/agent/tools.go` or a small `internal/agent/compact.go`):
  - Strip ANSI/control characters (keep newlines/tabs); trim trailing whitespace.
  - Collapse runs of 3+ blank lines to one.
  - Cap at `maxInspectOutputLines` (default 160) and `maxInspectOutputBytes` (default 12 KiB) per command. Preserve the first 75% and last 25% of lines, insert `[... N lines omitted ...]`.
  - For batch results, cap the aggregate at 32 KiB and mark truncation.
  - Always preserve error/stderr lines and the exit/duration header.
- Apply to `context_cmd` output too (cap 8 KiB / 120 lines) before inserting into the system prompt.
- Keep the full stdout/stderr in `RunCollector`/audit logs (do not lose audit fidelity); only the model-facing message is compacted.
- Do not implement history summarization/LLM-based compaction in this phase; it adds calls and cost.

**Tests**

- Output > line/byte cap is compacted head+tail with the omitted marker; error lines remain.
- Batch aggregate cap; audit record still has the original stdout.
- System prompt context_cmd cap.

---

### A6. Chat rebuilds config, router, fingerprint, and client per turn; pre-flight runs twice

**Evidence**

- `runChat` calls `runPromptArgsWithHistory` per turn (`cmd/lnta/main.go:995-1083`).
- `runPromptArgsWithHistory` (`cmd/lnta/main.go:1085-1135`) calls `fingerprint.Fingerprint()`, `packs.NewRouter(...)`, `agent.LoadConfigDir(...)`, and `agent.NewOpenAIClient(cfg)` on every turn. It also calls `SetDefaultRouter` repeatedly.
- `runPrompt` also fingerprints/routes before creating the orchestrator (`cmd/lnta/main.go:661-681`), then `Orchestrator.Run` fingerprints and routes **again** (`internal/agent/orchestrator.go:279-302`). If user packs change between the two selections, the pack used for `AllowedPaths`/progress (main.go) can differ from the pack used for tool deps (Run). This is a correctness risk, not just overhead.

**Fix**

- Introduce a `chatSession` struct in `cmd/lnta/main.go` holding `cfg`, `client`, `router`, `sys`, `projectRoot`. Create it once in `runChat`; reuse it for every turn.
- Add `WithSelectedPack(pack)` and `WithSystemContext(sysCtx)` options to `Orchestrator`; when provided, `Run` skips duplicate fingerprint/routing and uses the exact pack the CLI displayed and built the executor for. If not provided, keep current behavior for library/tests.
- In one-shot `runPrompt`, select once and pass the selection to `Orchestrator`.
- Gate the `[warn] fingerprint/routing took ...` lines behind verbose events (or remove; they are developer diagnostics).

**Tests**

- `WithSelectedPack` uses the supplied pack and does not call the router (`router` can be nil in the test, or use a counting fake).
- Chat session reuse: a testable helper constructs the session once; unit-test the helper, not the full bubbletea loop.
- One-shot pack selection appears once in verbose events.

---

### A7. Routing miss for network-usage prompts

**Evidence**

- Prompt: "find top 5 apps that spend the highest network data" → `[Pack: general-diagnostics]`.
- `packs/network-ports-processes.md` triggers are only `port`, `listening`, `ss -tulpn`, `lsof`, `network port`, `what is using port` (lines 4–10). "network" alone and "data"/"bandwidth"/"traffic" are absent.
- That pack's `verify_cmd` is `ss -tulpn | grep "${port}"` (line 15), so it cannot serve read-only bandwidth diagnostics that have no `${port}` artifact.
- `internal/packs/packs.go:285-370` scoring is deterministic and fast (<5ms); the issue is trigger coverage, not router speed.

**Fix**

- Add `packs/network-usage.md` (embedded automatically by `packs/*.md`):
  ```yaml
  ---
  id: network-usage
  name: Network Usage and Bandwidth
  triggers:
    - network data
    - data usage
    - bandwidth
    - network usage
    - traffic
    - top apps network
    - per-process network
    - network consumption
    - network traffic
  allowed_paths: []
  required_bins: []
  context_cmd: true
  verification_required: false
  ---
  ```
  Body: read-only guidance that tells the model to batch one `inspect_system` call with `commands[]`:
  - `ss -tinp` (per-socket bytes; note root may be required for process names),
  - `cat /proc/net/dev` (interface totals),
  - `command -v nethogs iftop vnstat; nethogs -t -c 1 2>/dev/null | head -40; iftop -t -s 1 2>/dev/null | head -60; vnstat --oneline 2>/dev/null | head -20`,
  - fallback `lsof -i -n -P | head -40`.
  Explain that per-process network accounting requires `nethogs`/`iftop`/`ss -tinp`; if unavailable, report interface totals and state the limitation. No writes. No `verify_cmd` (read-only diagnostic, `verification_required: false`).
- Add a router test: the screenshot prompt selects `network-usage` (or at least not `general-diagnostics`), and a port prompt still selects `network-ports-processes`.
- Optionally add `network` as a trigger to `network-ports-processes` only if the port pack remains the right target for generic "network" prompts; otherwise leave it alone to avoid stealing bandwidth queries.
- Update `packs/general-diagnostics.md` guidance to suggest the specialized pack when appropriate (already says "Suggest which specialized pack may be relevant"; keep).

**Note:** read-only packs with `verification_required: false` return `TASK_COMPLETE_UNVERIFIED` and exit code 6 (`internal/agent/exitcodes.go:119-120`). This is existing `general-diagnostics` behavior; changing exit-code semantics is out of scope for this fix. Document it in the pack body or user guide if needed.

---

### A8. Provider parameter compatibility

**Evidence**

- Requests always set `MaxCompletionTokens` (`orchestrator.go:378`). Some OpenAI-compatible servers only accept `max_tokens`; o1-series requires `max_completion_tokens` (`go-openai chat.go:267-275`).
- Adding `reasoning_effort`, `verbosity`, `service_tier`, and `stream_options` can produce 400/422 errors on providers that do not support them.

**Fix**

- Implement one-shot capability fallbacks (A2/A3):
  - If an error indicates `max_completion_tokens` is unsupported, retry with `MaxTokens` (and vice versa).
  - If `reasoning_effort`/`verbosity`/`service_tier` is unsupported, retry without that field.
  - If `stream_options` is unsupported, retry without `StreamOptions` and use estimates.
- Log each fallback once per run in verbose mode (e.g., `[verbose] provider rejected stream_options; falling back to estimated tokens`).
- Do not retry on auth, rate-limit, timeout, or network errors.
- Add unit tests with fake clients returning typed errors for each fallback.

---

### A9. No benchmark gate for calls/tokens

**Evidence**

- `cmd/lnta-eval` measures completion rate, verification, unsafe-action block, pre-flight latency, and total turns (`cmd/lnta-eval/main.go:38-60`), but not tokens or a batched-inspection scenario.

**Fix**

- Add a `batch-inspect` scenario where the mock LLM emits one `inspect_system` call with 3 commands, then `complete_task`. Assert `totalTurns == 2` and that all 3 command results reached the second request.
- Extend `scenarioResult`/metrics with model calls and (when the mock provides usage) prompt/completion tokens; print them in the markdown table.
- Add a `cmd/lnta-eval` assertion/threshold: `batch-inspect` calls ≤2; fail the eval if calls exceed the threshold. Keep existing scenarios passing.
- Add a small unit test that the `commands[]` path records 3 commands in `RunSummary`.

---

## 4. Audit B — Terminal UI/UX

### B1. Debug logs leak to every TTY run

- `[model request n/m] waiting for provider response` (`orchestrator.go:363`) and `response received in ...` (`:394`) print whenever stderr is a TTY, regardless of flags.
- `  ▶ Inspecting system...` (`orchestrator.go:500-510`) prints unconditionally when `!commandOnly`, even for `--json`.
- `[Pack: ...] • [Planning]` prints to stdout (`cmd/lnta/main.go:715,1106,233`), mixing progress into stdout.
- `[warn] fingerprint/routing took ...` (`orchestrator.go:284-301`) leaks developer diagnostics.
- There is no root `--verbose` flag; only `lnta doctor --verbose` exists (`cmd/lnta/main.go:432`).

### B2. No live progress indicator or ephemeral thought summary

- The terminal shows nothing between provider requests, then dumps a completion-time line.
- Repeated `▶ Inspecting system...` lines accumulate instead of being replaced by the next phase.
- No elapsed time, no first-token indicator, no spinner, no cancellation cleanup.

### B3. Primitive visual design

- `StatusLine` renders bracketed pills (`[Pack: ...]`, `[Planning]`) with basic ANSI colors (`internal/ui/renderer.go:82-135`).
- `renderResult` prints a literal `## Result` heading (`cmd/lnta/main.go:846-907`) and the raw result text; markdown from the model (lists, code blocks) is not rendered.
- `VerificationReceipt` (`internal/ui/renderer.go:220-300`) has a rounded border but no width awareness; long paths/commands can overflow narrow terminals.
- `mutedStyle` uses ANSI color 8, which is low-contrast on some dark themes; no adaptive light/dark palette.
- Chat prompt is a bare `lnta> ` (`internal/ui/chat_prompt.go:26`).

### B4. stdout/stderr and non-TTY behavior

- Progress goes to stdout via `fmt.Println(ui.StatusLine(...))` and `fmt.Printf("  ▶ ...")`; final result also goes to stdout. Pipes/CI capture progress text.
- Non-TTY runs should be quiet (no spinner, no ANSI, no progress), with the final result/receipt on stdout and errors on stderr.
- `--json` must emit clean JSON on stdout; progress/debug must never contaminate it.
- `--command-only` must emit only the verified command on stdout.

### B5. No summary of work done

- Users cannot see how many requests/tokens a run used without digging into logs/summary JSON; adding a compact final line (`✓ Done in 8.4s · 2 requests · 5.1k tokens`) gives immediate feedback and makes regressions visible.

---

## 5. Target UX

### 5.1 Default (TTY, no `--verbose`)

```text
  ◆ LNTA  general-diagnostics · gpt-4o-mini
  ⠋ Thinking… 4.2s
```

The line is updated in place (single line, `\r` + clear-to-end). As phases change it becomes:

```text
  ⠹ Inspecting system… (3 checks)
  ⠸ Writing response… 1.2s
  ⠋ Thinking… 2.1s
```

On success, clear the spinner line and print:

```text
  ✓ Done in 8.4s · 2 requests · 5.1k tokens

  Result
  ──────
  Top 5 apps by network usage:
  1. …
  …

  ╭─ VERIFICATION RECEIPT ───────────────────────────╮
  │ Status   COMPLETED                               │
  │ Run ID   run-20261216T194736.123456789-1         │
  │ Changed  (none)                                  │
  ╰──────────────────────────────────────────────────╯
```

Rules:

- Header on stderr; spinner on stderr; final result and receipt on stdout.
- The spinner shows the current phase and elapsed time; it is replaced by the next phase ("summary of the thinking" = action/phase, never chain-of-thought).
- On error/cancel: clear the spinner line, print `  ✗ Failed after 6.2s` (stderr), then the actionable error. No dangling `\r` or half-line.
- No ANSI or spinner when stdout/stderr is not a TTY, `NO_COLOR` is set, or `TERM=dumb`. In non-TTY, print only the final result/receipt (and errors).
- Width: truncate the spinner line to terminal width minus 1 (use `term.GetSize` from `charmbracelet/x/term`); never wrap it.
- `--json` and `--command-only`: no header, no spinner, no progress; exact existing stdout contract.

### 5.2 Verbose (TTY, `--verbose`)

```text
[verbose] pack=network-usage (routed in 1.2ms) model=gpt-4o-mini
[verbose] context_cmd=ss --version (exit 0, 12ms)
[model request 1/12] waiting for provider response
[model request 1/12] first token in 1.4s; complete in 4.8s
[usage] prompt=3,210 completion=412 total=3,622 (cached=0 reasoning=0)
[tool] inspect_system scope=host commands=3
  $ ss -tinp
  $ cat /proc/net/dev
  $ nethogs -t -c 1
  -> exit 0, 84 lines, 6.2 KiB, 412ms
[model request 2/12] waiting for provider response
[model request 2/12] first token in 0.9s; complete in 1.6s
[usage] prompt=4,102 completion=180 total=4,282 (cached=3,210 reasoning=0)
[tool] complete_task outcome=completed
[run] completed in 6.8s, 2 requests, 7,904 tokens
```

Rules:

- Verbose logs go to stderr; final result/receipt still go to stdout.
- No spinner in verbose mode (or a spinner only if it does not interleave with log lines; simplest: no spinner).
- Sanitize all model/tool text before printing (no control/bidi characters). Never print secrets or full tool outputs; print command summaries, exit codes, durations, line/byte counts.
- `--verbose` is a persistent root flag, available to one-shot, `--local`, and `chat`. `lnta doctor --verbose` remains compatible (local flag already exists; avoid duplicate flag registration conflict).

### 5.3 Chat

```text
  ◆ LNTA chat  ·  model gpt-4o-mini
  Commands: /help · /undo <run_id> · /packs · /reset · /exit
  ╭──────────────────────────────────────────────╮
  │ ❯ ask lnta…                                  │
  ╰──────────────────────────────────────────────╯
```

- Styled prompt (`❯` accent, dim hint); existing history editing and cancellation behavior preserved.
- Each turn uses the same progress/spinner behavior and respects `--verbose`.
- A compact per-turn summary line (duration/requests/tokens) is shown; full details in verbose.

### 5.4 Visual system

- Adaptive palette via `lipgloss.AdaptiveColor` (light/dark), with a small semantic set: accent (purple/cyan), success (green), warning (amber), error (red), muted (gray).
- Header: `◆ LNTA` bold accent, pack/model dim; no bracketed raw pills.
- Spinner: Braille frames `⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏`; ASCII fallback `|/-\` when `TERM=dumb` or non-Unicode locale is detected.
- Result markdown: render with `github.com/charmbracelet/glamour` (`v1.0.1` is available and requires Go 1.24+; project is on Go 1.27). Use width-aware wrap, dark style, no emoji. On error or plain mode, fall back to sanitized plain text.
- Receipt: width-aware rounded box; labels aligned; long paths/commands wrapped; `min(width-2, 78)` cap; no overflow at 60 columns.
- ASCII/plain fallbacks for `✓`/`✗` when color/profile is disabled? Keep Unicode symbols (standard on Linux terminals) but ensure `NO_COLOR` removes color, not layout.
- No giant ASCII art, no box around every line, no per-token printing in default mode.

---

## 6. Design decisions (calls made in this brief)

| ID | Decision | Reason |
|---|---|---|
| D1 | Add an `agent.Observer` event interface + `WithObserver` option; remove direct UI prints from the agent package. | Keeps orchestration testable and lets the CLI own TTY/verbose/color decisions. |
| D2 | Add `commands[]` to `inspect_system`, keeping `command`/`cmd`. | Backward compatible with existing packs/prompts/tests; solves the serial-inspection root cause. |
| D3 | `reasoning_effort: auto` defaults to `low` only for known reasoning-model families; explicit config overrides; one-shot fallback on provider 400. | Big latency win for reasoning models without breaking `gpt-4o-mini`/Ollama. |
| D4 | Request actual usage via `stream_options.include_usage` when `stream_usage` is true, with fallback to estimates. | Accurate budget/metrics; providers vary. |
| D5 | Compact model-facing inspection output (head+tail, line/byte caps); keep full output in audit logs. | Cuts prompt tokens without losing audit fidelity. |
| D6 | Add `packs/network-usage.md`; do not overload `network-ports-processes`. | Correct routing for bandwidth prompts; port pack has a port-specific verifier. |
| D7 | Hand-rolled spinner goroutine in `internal/ui/progress.go`, not a full Bubble Tea program for one-shot runs; use `glamour` for final markdown. | The loop is synchronous; a goroutine + `\r`/clear is simpler, works with `huh` approvals, and avoids restructuring the agent into Elm. |
| D8 | `max_total_tokens` default 64000; keep circuit breaker. | Prevents premature aborts while retaining runaway protection. |
| D9 | Persistent `--verbose` on root; no `--quiet` flag. | Non-TTY is quiet by default; `--verbose` covers debugging. |
| D10 | Keep `ui.StatusLine` exported for compatibility/tests, but stop using it for live run progress. | Avoids breaking `internal/ui` callers and existing tests. |

---

## 7. Implementation plan

### Phase 0 — Baseline + observability + `--verbose` (no visual behavior change yet)

**Task 0.1 — Event/observer plumbing**

- Create `internal/agent/events.go` with `EventKind`, `Event`, `Observer` interface, and `WithObserver`.
- Add `observer Observer` and `stats Stats` to `Orchestrator`; add `Stats()`.
- Emit events from `Run` (phase: gathering context/planning), `runLoop` (model request/first token/model done/tool start/tool done/run done), and `collectStreamedCompletion` (first token callback).
- Replace direct `fmt.Fprintf(os.Stderr, ...)` / `fmt.Printf("  ▶ ...")` with `o.observe(...)`. Keep `[warn]` lines behind verbose events only.
- Add `RunSummary` fields: `ModelRequests int`, `DurationMs int64`, `FirstTokenMs int64`, `CachedTokens int`, `ReasoningTokens int` (JSON additive).
- Tests: `TestObserverReceivesModelAndToolEvents`, `TestNoDirectOutputWithoutObserver`, `TestRunSummaryStats`.
- Narrow checks: `go test ./internal/agent -run 'Observer|Stats|Summary'`.

**Task 0.2 — Root `--verbose` flag + simple stderr logger**

- Add `verboseOutput bool` and `rootCmd.PersistentFlags().BoolVar(&verboseOutput, "verbose", false, "Show model requests, token usage, tool details, and timings on stderr")`.
- Implement a temporary `verboseObserver` in `cmd/lnta/main.go` (or `internal/ui`) that logs events to stderr. Do not wire the spinner yet.
- Ensure `--json` and `--command-only` suppress all progress/verbose output on stdout.
- Handle the existing `doctor --verbose` local flag so it does not conflict (persistent + local same name is allowed in Cobra, but the local flag shadows; verify `lnta doctor --verbose` still works).
- Tests: flag parsing; `--json` stdout remains valid JSON with verbose events on stderr; `--command-only` stdout contains only the command.

**Task 0.3 — Eval metrics baseline**

- Extend `cmd/lnta-eval` with model-call and token metrics; add a `batch-inspect` scenario (can initially fail/mark expected until Phase 1).
- Run `go run ./cmd/lnta-eval`; record baseline.

### Phase 1 — Fewer model calls

**Task 1.1 — `inspect_system` `commands[]`**

- Update `CoreTools` schema (`internal/agent/tools.go:84-110`), `inspectInput`, `decodeToolArgs`, `inspectSystem` (refactor `runSingleInspect`), and `validateStreamedToolCalls` (>4 inspect calls per response rejected).
- Preserve `INSPECT_BLOCKED` fail-closed behavior; continue on ordinary `TOOL_ERROR` within a batch.
- Add per-command labels, total cap 32 KiB, per-command output cap 12 KiB/160 lines (or defer compaction to Phase 2; shape the return type so Phase 2 can plug in).
- Tests as listed in A1.
- Narrow checks: `go test ./internal/agent -run 'Inspect|Commands|EventArgs|StreamedToolCalls'`.

**Task 1.2 — Prompt rules**

- Update `buildSystemPrompt` tool rules (`orchestrator.go:923-930`) to require `commands[]` for independent checks and forbid one-inspect-per-turn batching.
- Update the `inspect_system` description to mention `commands[]` and the 8-command limit.
- Tests: `TestSystemPromptRequiresBatchedInspectCommands`.

**Task 1.3 — `network-usage` pack**

- Add `packs/network-usage.md` (frontmatter + body) with read-only batch guidance, `verification_required: false`, `context_cmd: true`.
- Ensure the embed includes it automatically (`embedded_packs.go` uses `packs/*.md`; verify).
- Add router tests:
  - "find top 5 apps that spend the highest network data" → `network-usage`.
  - "what is using port 8080" → `network-ports-processes`.
- Run `go test ./internal/packs`.

**Task 1.4 — Eval scenario `batch-inspect`**

- Mock LLM emits one `inspect_system` with 3 commands, then `complete_task`.
- Assert `totalTurns == 2`; assert all 3 command outputs are present in the second request (mock can inspect its received messages).
- Add metrics row.

**Phase 1 acceptance:** batch scenario uses 2 provider requests; all existing eval scenarios pass; `go build ./...`.

### Phase 2 — Faster and cheaper provider/context handling

**Task 2.1 — Config + request options + fallbacks**

- Add `ReasoningEffort`, `Verbosity`, `ServiceTier`, `StreamUsage`, `MaxTotalTokens` to `Config`/`configFile`/`LoadConfigDir`/`SaveConfigFile` with validation.
- Add `reasoningEffort()` / `verbosity()` helpers and `isReasoningModel()`.
- Set request fields; implement one-shot fallback classifier for rejected optional params (`reasoning_effort`, `verbosity`, `service_tier`, `stream_options`, `max_completion_tokens`).
- Wire `MaxTotalTokens` into `New()` unless `WithBudgetTracker` was used.
- Update `docs/USER_GUIDE.md` config template and provider templates.
- Tests: config round-trip/validation; request-field tests; fallback tests; budget test.
- Narrow checks: `go test ./internal/agent -run 'Config|Reasoning|Verbosity|Budget|Fallback|Request'`.

**Task 2.2 — Actual usage + stream first token**

- Update `collectStreamedCompletion` to return usage/first-token signal/reasoning token count; handle the usage-only chunk with empty choices.
- Use actual usage for `RecordTokens`, budget, and `RunSummary`; fallback to estimates if nil.
- Tests: usage chunk, no-usage fallback, first-token callback, reasoning-token recording.
- Narrow checks: `go test ./internal/agent -run 'Stream|Usage|FirstToken|Budget'`.

**Task 2.3 — Output compaction**

- Add `compactInspectOutput` (line/byte caps, strip control chars, head+tail marker, preserve errors); apply to command output, batch aggregate, and `context_cmd` in `buildSystemPrompt`.
- Keep full outputs in `RunCollector`.
- Tests: cap boundaries, error preservation, context_cmd cap.
- Narrow checks: `go test ./internal/agent -run 'Compact|InspectOutput|Context'`.

**Task 2.4 — Reuse pre-flight and chat session**

- Add `WithSelectedPack` + `WithSystemContext` to `Orchestrator`; `Run` skips duplicate routing/fingerprint when supplied.
- Add `chatSession` in `cmd/lnta/main.go`; create once; reuse router/client/config/sys across turns. One-shot `runPrompt` selects once and passes the selection.
- Remove duplicate `SetDefaultRouter` per chat turn.
- Tests: selected-pack bypass, stats/pre-flight event count, helper/session test.
- Narrow checks: `go test ./internal/agent ./cmd/lnta`.

**Phase 2 acceptance:** reasoning model gets low effort by default with fallback; actual usage recorded; eval tokens reduced; chat does not reload packs/client per turn.

### Phase 3 — Progress UI and verbose gating

**Task 3.1 — `internal/ui/progress.go`**

- Implement `Progress` with:
  - `NewProgress(out, err io.Writer, verbose bool, opts ...ProgressOption)` (test-only `WithTTY(bool)` and `WithWidth(int)` options).
  - `Observe(agent.Event)` handling phases, model requests, tool start/done, token usage, run done.
  - Spinner goroutine (80ms tick) writing to stderr with `\r\x1b[2K`, width truncation, Braille/ASCII frames.
  - `Start()`/`Stop()` with `sync.Once` cleanup; no goroutine leaks; no ANSI when not TTY, `NO_COLOR`, or `TERM=dumb`.
  - Verbose mode prints plain event lines to stderr, no spinner.
  - `Summary` line: elapsed, requests, tokens.
- Tests:
  - Non-TTY emits no ANSI/spinner; verbose emits lines.
  - TTY buffer emits spinner updates and clears the line on Stop.
  - Width truncation at 20/60 columns.
  - `Observe` phase transitions (Thinking → Inspecting → Writing → Done).
  - Stop is idempotent; concurrent Stop/observe does not race (`go test -race`).

**Task 3.2 — Wire CLI**

- `runPrompt`: create `Progress` after config/client setup (preserves the v0.1.9 first-run error fix); pass `WithObserver(progress)`; `defer progress.Stop()`; remove `fmt.Println(ui.StatusLine(...))`; print final result after `Stop`.
- `runLocalOllama`: same wiring; replace `Offline mode: ...`/`Prompt: ...` raw lines with header/verbose.
- `runPromptArgsWithHistory`/`runChat`: per-turn progress; suppress header after first turn; respect `--verbose`.
- Move all progress to stderr; keep final result/receipt on stdout.
- Ensure `--json`/`--command-only` never construct a progress spinner.
- Remove agent-side debug prints (already in Phase 0); verify with `rg 'model request|▶ Inspecting'`.
- Tests: PTY integration (if a PTY helper is added; otherwise `internal/ui/progress_test.go` + manual matrix). Use `script -qec` or a small PTY test only if it does not add flaky CI dependencies.

**Task 3.3 — Chat prompt polish**

- Update `internal/ui/chat_prompt.go`: styled `❯` prompt, dim placeholder/hint, preserve existing key behavior/history tests. If Bubble Tea styling makes tests fragile, keep the model logic and style only `View()`.
- Add a chat header in `runChat` (`◆ LNTA chat · model`).

**Phase 3 acceptance:** default transcript matches Section 5.1; verbose matches Section 5.2; no `[model request]`/`▶ Inspecting` without `--verbose`; spinner clears on success, error, and Ctrl+C; non-TTY is clean.

### Phase 4 — Visual polish

**Task 4.1 — Palette, header, result, receipt**

- Update `internal/ui/renderer.go`:
  - Adaptive palette; semantic styles; replace basic ANSI 8–15 with `lipgloss.AdaptiveColor`.
  - `Header(pack, model string) string` (or in `progress.go`) with `◆ LNTA`, pack/model dim.
  - `RenderResult(result string, width int) string`: use `glamour` for markdown when TTY/color; fallback to sanitized plain text. Keep the `Result` heading styled, not literal `## Result`.
  - `VerificationReceipt`: width-aware (`min(width-2, 78)`), wrapped paths/commands, aligned labels, no overflow at 60 columns.
  - Keep `StatusLine` exported and its test behavior; optionally restyle pills for compatibility.
- Add dependency: `go get github.com/charmbracelet/glamour@v1.0.1` (or current compatible v1; verify `go mod tidy`, `go build`, static build). Remove any unused deps with `go mod tidy`; do not remove direct deps needed by tests.
- Tests: renderer golden-ish assertions (contains labels, no overflow at widths 60/120, NO_COLOR/TERM=dumb no ANSI, long paths wrap, markdown list/code renders or falls back).
- Manual PTY matrix: 60/120/200 columns, dark/light (if available), `NO_COLOR=1`, `TERM=dumb`, non-TTY pipe, `--verbose`, `--json`, `--command-only`, Ctrl+C mid-request, approval prompt (progress must stop before `huh.Confirm`).

**Task 4.2 — Chat visuals**

- Style chat header/prompt consistent with the palette; keep input behavior identical.
- Ensure spinner and Bubble Tea prompt do not fight over the terminal: prompt exits before the agent run starts; progress starts after.

### Phase 5 — Docs, release metadata, verification

- Update `README.md` (flags table: `--verbose`; performance notes), `docs/USER_GUIDE.md` (config fields, output modes, examples), `CHANGELOG.md` (new `v0.1.10` entry, dated), and add an audit record if desired (e.g., `docs/PERFORMANCE_UX_AUDIT_0.1.10.md`).
- Bump fallback version to `0.1.10` in `version.go`, `Formula/lnta.rb`, `README.md` pinned filenames, `scripts/apt/generate-index.sh` per `AGENTS.md`. Do not tag/push without explicit user authorization.
- Run:
  ```bash
  gofmt -w <changed files>
  go mod tidy
  go test ./...
  go vet ./...
  go build ./...
  golangci-lint run   # if available
  go run ./cmd/lnta-eval
  goreleaser check    # if available
  ```
- Manual PTY checks from Task 4.1.
- Review with `code-reviewer`/`adversarial-reviewer`; confirm no security invariants changed.

---

## 8. Acceptance criteria

| Area | Criterion | How to verify |
|---|---|---|
| Calls | A 3-independent-check diagnostic uses ≤2 provider requests (one batched inspect + completion). | `cmd/lnta-eval` `batch-inspect`: `totalTurns == 2`; mock request log. |
| Tokens | Eval scenario prompt+completion tokens reduced ≥40% vs baseline; live run reports actual usage when provider supports it. | Eval table; verbose `[usage]` lines; `RunSummary` JSON. |
| Latency | `reasoning_effort=low`/`verbosity=low` sent for known reasoning/gpt-5 models; fallback works on provider rejection. | Unit tests; verbose request/fallback logs. |
| First token | Spinner/phase visible within 100ms of run start; first-token latency recorded. | TTY test + verbose `[model request] first token` line. |
| UI default | No `[model request]`, `▶ Inspecting`, pack pills, token usage, or timings without `--verbose`. | PTY transcript; `rg` output check. |
| UI verbose | All request timings, usage, tool details appear on stderr with `--verbose`; stdout unchanged. | PTY transcript; `--json` stdout parses. |
| Spinner | One line updated in place; clears on success, error, Ctrl+C; no wrapping at 60/120/200 columns. | `internal/ui/progress_test.go`; manual PTY. |
| Non-TTY | No ANSI/spinner; only final result/receipt on stdout; errors on stderr. | `lnta ... | cat`; `TERM=dumb`; `NO_COLOR=1`. |
| JSON | `--json` stdout is valid JSON; new fields are additive; no progress contamination. | `go test ./cmd/lnta`; `jq` parse. |
| Command-only | stdout contains only the verified command; no progress. | `lnta --command-only ... | cat -A`; test. |
| Security | No new tools; sandbox/approval/verification semantics unchanged; `INSPECT_BLOCKED` still fail-closed; batch commands run inside the same read-only sandbox. | Existing tests + review; new batch tests. |
| Routing | "network data" prompt routes to `network-usage`; port prompt routes to `network-ports-processes`. | `internal/packs` test. |
| Quality | `go test ./...`, `go vet ./...`, `go build ./...` pass; `golangci-lint run` clean if installed; `cmd/lnta-eval` passes with thresholds. | Commands above. |

---

## 9. Guardrails and non-goals

- **Do not** add a raw shell/bash tool or bypass the four typed tools.
- **Do not** weaken `bwrap`/Landlock, host-scope restrictions, credential masking, `allowed_paths`, approval, or verification.
- **Do not** run `commands[]` concurrently in Phase 1; deterministic sequential execution is enough and avoids sandbox/audit concurrency risk.
- **Do not** print or store raw chain-of-thought/`reasoning_content`; only phase summaries and token counts.
- **Do not** change exit codes or `TASK_COMPLETE`/`TASK_COMPLETE_UNVERIFIED` semantics. Read-only `verification_required: false` packs still exit 6; document it if relevant.
- **Do not** make `--json` incompatible; new fields must be additive and omitempty where appropriate.
- **Do not** rely on a real API key in tests/CI; use mock streams and a local stub.
- **Do not** add a heavy TUI framework dependency unless needed; `glamour` is the only planned new direct dependency. `go mod tidy` may remove unused transitive entries, but do not remove libraries used by existing features.
- **Do not** print model/tool text unsanitized; use `shell.SanitizeForDisplay` or equivalent for terminal display.
- **Do not** tag, push, or publish without explicit user authorization.

---

## 10. Appendix

### 10.1 Evidence index (baseline `ff8a30e`)

| Area | File:line |
|---|---|
| Request logging | `internal/agent/orchestrator.go:363,394` |
| Request construction | `internal/agent/orchestrator.go:369-380` |
| Tool progress print | `internal/agent/orchestrator.go:500-510` |
| Stream collector | `internal/agent/orchestrator.go:632-713` |
| Tool-call validation | `internal/agent/orchestrator.go:715-772` |
| Tool argument validation | `internal/agent/orchestrator.go:775-835` |
| System prompt/tool rules | `internal/agent/orchestrator.go:881-932` |
| Token estimates | `internal/agent/orchestrator.go:975-1000` |
| `inspect_system` schema/func | `internal/agent/tools.go:84-110,175-315` |
| `complete_task` | `internal/agent/tools.go:580-700` |
| Budget defaults | `internal/agent/budget.go:22-33` |
| Config defaults/loading | `internal/agent/config.go:20-31,70-95,294-360` |
| Client construction | `internal/agent/orchestrator.go:186-205` |
| Router scoring | `internal/packs/packs.go:285-370` |
| Network pack triggers/verify | `packs/network-ports-processes.md:4-15` |
| General diagnostics pack | `packs/general-diagnostics.md:1-24` |
| Status line/receipt | `internal/ui/renderer.go:82-135,220-300` |
| Chat prompt | `internal/ui/chat_prompt.go:24-27` |
| One-shot prompt/status | `cmd/lnta/main.go:642-770` |
| Result rendering | `cmd/lnta/main.go:846-907` |
| Chat/session loop | `cmd/lnta/main.go:995-1135` |
| Root flags | `cmd/lnta/main.go:590-620` |
| Doctor verbose flag | `cmd/lnta/main.go:432` |
| Run summary | `internal/audit/runs.go:41-95,196-260` |
| Eval harness | `cmd/lnta-eval/main.go:38-60,150-190,365+` |

### 10.2 Config example

```yaml
# ~/.config/lnta/config.yaml
api_key: "your-api-key-here"
base_url: "https://api.openai.com/v1"
model: "gpt-4o-mini"
temperature: 0.2
max_tokens: 4096
timeout_sec: 120
max_turns: 12            # 1–24
max_total_tokens: 64000  # cumulative billed tokens per task
reasoning_effort: auto   # auto | none | minimal | low | medium | high
verbosity: auto          # auto | low | medium | high
service_tier: ""         # "" | auto | default | flex | priority (priority may cost more)
stream_usage: true       # falls back to estimates if unsupported
gc_max_runs: 100
gc_max_mb: 100
```

### 10.3 Useful commands

```bash
# Narrow tests while iterating
go test ./internal/agent -run 'Inspect|Commands|Usage|Reasoning|Budget|Observer'
go test ./internal/ui -run 'Progress|Receipt|Status|Chat'
go test ./internal/packs
go test ./cmd/lnta

# Full gate before claiming done
gofmt -l .
go vet ./...
go build ./...
go test ./...
go run ./cmd/lnta-eval
golangci-lint run
goreleaser check

# PTY manual checks (use a disposable HOME so no real config is touched)
HOME=$(mktemp -d) TERM=xterm-256color ./lnta "find top 5 apps that spend the highest network data"
HOME=$(mktemp -d) TERM=xterm-256color ./lnta --verbose "find top 5 apps that spend the highest network data"
HOME=$(mktemp -d) NO_COLOR=1 TERM=dumb ./lnta "find top 5 apps that spend the highest network data"
./lnta --json "find top 5 apps that spend the highest network data" | jq .
```

### 10.4 Suggested commit sequence

1. `feat(agent): add observer events, stats, and verbose gating`
2. `feat(agent): batch read-only inspect_system commands`
3. `feat(packs): add network-usage instruction pack`
4. `feat(agent): control reasoning effort/verbosity and record actual usage`
5. `perf(agent): compact tool output and reuse chat session/preflight`
6. `feat(ui): add live progress spinner and move debug output behind --verbose`
7. `feat(ui): polish palette, markdown result, and width-aware receipt`
8. `docs: document performance and output modes; release v0.1.10`

### 10.5 Skill invocation reminder

Installed under `.claude/skills/` for local Claude use:

- Workflow: `brainstorming`, `writing-plans`, `executing-plans`, `systematic-debugging`, `test-driven-development`, `verification-before-completion`, `requesting-code-review`, `receiving-code-review`, `using-git-worktrees`, `finishing-a-development-branch`, `subagent-driven-development`, `dispatching-parallel-agents`, `using-superpowers`, `writing-skills`, `diagnosing-superpowers`.
- Repo-relevant added: `karpathy-coder`, `performance-profiler`, `code-reviewer`, `bash-linux`, `adversarial-reviewer`.

> `.claude/` is gitignored; these skills are local to this checkout. If the team wants them tracked, move them to a tracked directory and update `.gitignore` deliberately.
