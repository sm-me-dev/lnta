# ADR-0001: Host-scope inspection and verification of sandbox-hidden state

**Status:** Proposed (found during the v0.1.8 audit; not implemented)
**Deciders:** LNTA maintainers

## Context

The sandbox hides credential directories and runtime state (`~/.ssh`, `~/.gnupg`, `/run`, the user D-Bus, root-only tools) from every model-driven command. Two consequences were found:

1. **Host scope does not mask project credentials.** `inspect_system` with `scope: "host"` skips the project scan on purpose, so it still works in repositories containing symlinks. Home credential directories stay masked, but `.env`-style files in the current project can be read by a host-scope command such as `cat ./.env`.
2. **Some pack verifiers can never pass.** `verify_cmd` runs inside the same sandbox:
   - `ssh-gpg-permissions` stats `~/.ssh`, which is an empty tmpfs (mode 755, no keys).
   - `systemd-user-services` calls `systemctl --user`, which needs the user bus under the masked `/run`.
   - `ufw status numbered` (firewall verifier) needs root.

## Options

**Host scope**
- A. Leave as is and document (state after v0.1.8).
- B. Best-effort walk of the project that masks credential-named regular files and ignores symlinks, run for host scope only. Non-breaking, adds one bounded scan.
- C. Hide the whole project root from host scope. Strongest, but host inspection of a project that fails the strict scan would lose its only fallback.

**Verifiers**
- D. Leave; mark the affected packs as unverifiable (`verification_required: false`).
- E. Native Go verifiers that only `Lstat` masked paths (metadata, no content), as already done for `linux-desktop-entries`.
- F. Let a pack opt a specific path out of masking for verification: widens the sandbox, rejected.

## Decision (recommended)

B for host scope and E for `ssh-gpg-permissions`; D for verifiers that need root or the user bus, with the limitation stated in each pack's runbook. B and E touch the typed-tool contract (`inspect_system`, `complete_task`), so they need maintainer review rather than shipping inside a patch release.

## Consequences

- B adds a bounded scan to host commands and closes the project-credential gap without changing the CLI.
- E keeps the "model never sees key material" guarantee while making the verification gate meaningful.
- D is honest about what the gate can prove; users keep manual verification for root/bus-only state.

## Action items

1. Implement B behind the existing scan limits, with a regression test using a `.env` in the project.
2. Add a metadata-only native verifier for `ssh-gpg-permissions` in `complete_task` and the MCP `lnta_verify_task`.
3. Set `verification_required: false` (with a note) for packs whose verifier needs root or the user bus.
