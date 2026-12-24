# Release Notes

## Unreleased

### Terminal UX
- Stream model thinking, intermediate response text, and the final summary live in interactive terminals with sanitized, bounded output.
- Accept OpenAI-compatible providers that emit reasoning deltas in the `reasoning` field in addition to `reasoning_content`.

## v0.1.11 — 2026-12-16

### CI and packaging
- Fix strict pack validation by parameterizing fstab, Compose, and SSH/GPG verification against the selected target and installing the required desktop validator in CI.
- Keep the release binary below the 15 MB CI limit by replacing the heavyweight Markdown renderer dependency with a lightweight width-aware terminal renderer.
- Preserve plain output, narrow-width wrapping, common Markdown blocks, and TTY color behavior.

## v0.1.10 — 2026-12-16

### Performance
- Batch up to four independent read-only inspections and avoid repeating fingerprinting and pack routing in CLI runs.
- Add request, token, timing, and tool metrics to verbose diagnostics and the offline evaluation harness.
- Add opt-in provider reasoning, verbosity, and streamed usage settings; leave them unset by default for proxy compatibility.

### Terminal UX
- Replace default runtime detail with a transient phase indicator; show request, timing, token, and tool details only with `--verbose`.
- Improve Markdown results and verification receipts for narrow terminals, non-TTY output, and terminal-control sanitization.

### Packs and verification
- Add a network-usage pack that explains when per-application accounting is unavailable.
- Extend offline eval coverage for batched read-only questions and update the configuration guide.

## v0.1.9 — 2026-12-16

### Terminal UX
- Avoid showing the planning status before first-run configuration and client setup succeed.
- Document process exit codes and first-run setup guidance in `lnta --help`.
- Add `/help` to chat with the available commands and history keybindings.
- Raise the default model/tool round limit from 8 to 12, make `max_turns` configurable from 1 to 24, and show request timing in interactive terminals.
- Guide the agent to batch related read-only checks to reduce avoidable API round trips.
- Add a ranked terminal UX audit with observed behavior, resolutions, and environment limitations in `docs/UX_AUDIT_0.1.9.md`.

## v0.1.8 — 2026-12-16

### Security

- Landlock fallback: a working directory or project root of `/` no longer grants the whole filesystem; `/proc`, `/run`, `/dev` and the host `/tmp` are never granted through a broad directory rule, and masked credential paths that are symlinks are denied at their resolved target.
- Remote (`--ssh`) sandbox: credential masks now mirror the local list and are applied only to paths that exist; previously every remote command failed when any masked directory was absent. Remote commands no longer reject the CLI's relative working directory.
- Chat mode now honours `--explain` (no mutation tools), refuses `--ssh`/`--local` instead of silently running locally against a remote provider, uses `--config`, and gets the same executor and `allowed_paths` as one-shot runs.
- `write_scoped_file` no longer returns or stores the diff of files inside credential-masked locations (`~/.ssh`, `~/.gnupg`, ...); the human approver still sees it.
- Approval prompts: `mutate_system` reasons are single-line and bounded; model text rendered to the terminal and pasted by shell widgets is sanitized of control and bidi characters.
- A certified `TASK_COMPLETE` result can no longer be reclassified by phrases inside the model's summary.
- Credentials file is forced to mode 0600 on rewrite; additional credential files (`.pgpass`, `.my.cnf`, `.s3cfg`, `.boto`, agent config directories) are masked; audit redaction covers common provider tokens and JSON-style secrets; exported session files are 0600/0700.

### Correctness

- Backend selection no longer scans the current directory, so a symlink in an unrelated repository stops downgrading bubblewrap to Landlock.
- Landlock helper propagates the wrapped command's real exit status.
- `lnta --local "<prompt>"` runs the prompt instead of printing help; `--local` keeps piped stdin and refuses `--ssh`.
- `lnta undo` skips runs with nothing to undo, rejects unknown run ids, and Time Machine rollback no longer reports success as failure.
- Failed remote rollbacks keep their snapshot for retry instead of deleting the backups.
- MCP server: non-zero command exits return their output, notifications get no reply, `ping` is answered, Ctrl-C works while idle, and the reported version is the real one.
- `inspect_system` rejects `query` with project scope; `mutate_system` rejects an empty command.
- Pack validator: valid JSON output, `--strict` fails on warnings, and `--run-context-cmd` works; user packs load from the documented `~/.config/lnta/packs/`.
- Fixes to `git-repo-hygiene` and `ssh-gpg-permissions` pack commands, systemd and container detection, bash `lnta fix` capture, quoted `Exec=` paths, and malformed `config.yaml` no longer ignored; keyless local Ollama works.

### Known limitations

- See `docs/adr/0001-host-scope-and-sandbox-hidden-state.md` (host-scope project credentials; verifiers that need root or the user bus).

## v0.1.7 — 2026-10-27

### Host diagnostics

- Allow targeted host read-only commands to run in the sandbox without doing a project-tree or home-directory scan.
- Keep project inspection fail-closed and retain the typed `/proc` RAM report, which reads process names and RSS without reading process arguments or environments.
- Correct the `inspect_system` schema so a host query can use either a targeted command or the typed RAM query without the command/query mismatch.

### Validation

- Add regression coverage for host command routing, host tool argument validation, and project symlink refusal.

## v0.1.6 — 2026-10-27

### Diagnostics and outcomes

- Add a typed host RAM query backed by `/proc/meminfo` and `/proc/<pid>/stat`, reporting process RSS and grouped totals without reading process arguments or environments.
- Stop on unrecoverable or repeated inspection failures with an actionable blocked result; record blocked, completed, and completed-unverified outcomes distinctly in receipts, audit summaries, and exit codes.
- Keep unverified completion from claiming that the verification gate passed.

### Interactive experience

- Replace token-scanned chat input with an editable prompt that supports full-line text, cursor navigation, pasted prompts, and in-session prompt history.
- Retain bounded user/assistant context across chat prompts, add `/reset`, and keep each prompt's routing and verification run independent.
- Bind `Ctrl+X`, then `Ctrl+G` to the existing `lnta_fix` function in Zsh, Bash, and Fish while retaining `Ctrl+G` command conversion.

### Validation

- Add coverage for synthetic `/proc` data, project symlink refusal, blocked-run handling, chat editing and history, outcome receipts, and all shell bindings.
- Run the full test suite, race tests, build, vet, and configured lint checks.

## v0.1.5 — 2026-10-26

### Fixes

- Correct the RPM download link on the APT repository landing page to use the published `amd64` filename.
- Explain in `lnta doctor` that project credential masking scans the whole enclosing Git repository without following symlinks, and how to resolve a refused scan.
- Ignore Python bytecode and drop a stale ignore entry for the tracked embedded packs file.

## v0.1.4 — 2026-10-26

### Security and sandboxing

- Scan project trees without following symlinks; reject detected changes, unreadable entries, and scan-limit exhaustion before accepting a result.
- Find and mask credentials across hidden, generated, dependency, and Git directories with bounded entry, depth, path-count, and byte limits.
- Apply an architecture-aware seccomp policy to block socket and io_uring operations in Bubblewrap and Landlock execution.
- Require Landlock ABI 8 or newer, enforce aggregate rule and configuration budgets, and close inherited descriptors before executing commands.
- Document the sandbox limits and the pre-launch validation race boundary.

### Validation

- Add effective Bubblewrap and Landlock checks for credential denial, permitted reads, blocked writes and sockets, and inherited descriptor isolation.
- Add large-project and adversarial fixture benchmarks for scanning time, memory, allocations, Landlock rules, and configuration size.

## v0.1.3 — 2026-10-25

### Security and reliability

- Manage child process groups consistently and preserve distinct timeout, cancellation, output-limit, and cleanup errors.
- Prevent approved mutation commands and Landlock-confined commands from escaping their managed process group with `setsid` or `setpgid`.
- Bound streamed model responses by text size, tool-call count, per-call argument size, and aggregate completion size.
- Scan and mask credentials from the project root even when a command uses a nested working directory.
- Exercise effective Bubblewrap credential and filesystem restrictions with harmless sentinels; report host-policy-dependent integration skips explicitly.
- Keep the reported terminal/desktop instability unresolved; no cause was reproduced in this release audit.

### CLI, packaging, and validation

- Make `lnta doctor` return nonzero when a required check fails.
- Preserve stdin beginning, middle, and end markers for large piped input.
- Validate Debian package inputs and APT repository metadata, and ensure CI installs GoReleaser before packaging checks.
- Add lifecycle, stream-limit, credential-masking, and effective sandbox regression coverage.
