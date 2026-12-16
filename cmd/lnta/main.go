package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	lnta "github.com/sm-me-dev/lnta"
	"github.com/sm-me-dev/lnta/internal/agent"
	"github.com/sm-me-dev/lnta/internal/audit"
	"github.com/sm-me-dev/lnta/internal/fingerprint"
	"github.com/sm-me-dev/lnta/internal/mcp"
	"github.com/sm-me-dev/lnta/internal/packs"
	"github.com/sm-me-dev/lnta/internal/sandbox"
	"github.com/sm-me-dev/lnta/internal/shell"
	"github.com/sm-me-dev/lnta/internal/transport"
	"github.com/sm-me-dev/lnta/internal/ui"
)

var runIDSequence atomic.Uint64

var (
	userConfigDir  string
	explainMode    bool
	dryRunMode     bool
	commandOnly    bool
	jsonOutput     bool
	verboseOutput  bool
	sshTarget      string
	localModelFlag string

	titleStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	labelStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("10"))
	mutedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
)

var chatCmd = &cobra.Command{
	Use:   "chat",
	Short: "Start an interactive chat session",
	Long:  "Start an interactive multi-turn chat session preserving conversation history and active Run ID snapshots.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runChat()
	},
}

var undoCmd = &cobra.Command{
	Use:   "undo [run_id]",
	Short: "Undo a previous run by run id (defaults to the most recent run)",
	Long: `Undo a previous run by run id. If no run_id is provided, reverts the most recent run.

Use --interactive (-i) to launch the Time Machine TUI for selecting which run to undo.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		interactive, _ := cmd.Flags().GetBool("interactive")
		if interactive {
			return ui.RunTimeMachineForUndo()
		}
		runID := ""
		if len(args) == 1 {
			runID = args[0]
		} else {
			runID = latestRunID()
			if runID == "" {
				return fmt.Errorf("no run snapshots found; specify a run_id: lnta undo <run_id>")
			}
			fmt.Printf("No run_id specified; reverting most recent run %q\n", runID)
		}
		if runID != filepath.Base(runID) || runID == "." || runID == ".." {
			return fmt.Errorf("invalid run id %q", runID)
		}
		if _, err := os.Stat(filepath.Join(snapshotRoot(), runID)); err != nil {
			return fmt.Errorf("no snapshot for run %q (nothing to undo)", runID)
		}
		if err := sandbox.RollbackRun(runID); err != nil {
			return fmt.Errorf("undo %q: %w", runID, err)
		}
		fmt.Printf("undone run %q\n", runID)
		return nil
	},
}

var sessionsCmd = &cobra.Command{
	Use:   "sessions",
	Short: "Launch interactive Time Machine TUI to browse past runs",
	Long: `Launch the Time Machine TUI for browsing, inspecting, and rolling back past lnta runs.

The TUI shows a fuzzy-searchable list of past runs with their timestamps, prompts,
instruction packs, and status icons (✓ verified, ✗ failed, ↩ rolled back).

Key bindings:
  ↑/↓/j/k    Navigate the run list
  /          Filter runs by prompt or pack
  Tab        Switch between left (list) and right (detail) panes
  Enter/u    Roll back the selected run
  r          Resume an interactive chat session (planned)
  d          Export run as Markdown report and shell script
  q/Ctrl+C   Quit`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return ui.RunTimeMachine()
	},
}

// ollamaBaseURL is the OpenAI-compatible endpoint exposed by a local Ollama server.
const ollamaBaseURL = "http://127.0.0.1:11434/v1"

var modelsCmd = &cobra.Command{
	Use:   "models",
	Short: "List configured remote models and auto-discovered local Ollama models",
	Long: `List the currently configured remote LLM models and auto-discover local Ollama models
	running at http://127.0.0.1:11434/api/tags.

Use --local flag with a prompt to force 100% offline execution via the best detected local model.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := agent.LoadConfig()
		if err != nil {
			// Config may fail without an API key; that's OK for listing local models.
			cfg = nil
		}

		fmt.Println("Configured remote models:")
		if cfg != nil {
			fmt.Printf("  Model: %s (BaseURL: %s)\n", cfg.Model, cfg.BaseURL)
		} else {
			fmt.Println("  (no remote config — API key not set)")
		}

		fmt.Println("\nAuto-discovered local Ollama models:")
		discovered, hasToolCalling, discErr := agent.DiscoverLocalOllama()
		if discErr != nil {
			fmt.Printf("  Ollama discovery failed: %v (ensure Ollama is running at http://127.0.0.1:11434/)\n", discErr)
		} else if len(discovered) > 0 {
			for _, m := range discovered {
				tc := ""
				if hasToolCalling {
					tc = " [tool-calling]"
				}
				fmt.Printf("  - %s (size: %d bytes)%s\n", m.ID, m.Size, tc)
			}
		} else {
			fmt.Println("  No local Ollama models discovered (ensure Ollama is running at http://127.0.0.1:11434/)")
		}

		// If --local flag was provided with a prompt, run 100% offline via Ollama.
		if localModelFlag != "" {
			return runLocalOllama(localModelFlag, commandOnly)
		}

		return nil
	},
}

// runLocalOllama executes a prompt 100% offline using the best detected local
// Ollama model. It never contacts a remote LLM provider.
func runLocalOllama(prompt string, commandOnly bool) error {
	if sshTarget != "" {
		return agent.NewExitError(agent.ExitCodeGeneralError,
			fmt.Errorf("--local cannot be combined with --ssh: offline mode only runs on this machine"))
	}
	var pipeContext string
	if shell.IsStdinPipe() {
		ctx, _, err := shell.ReadPipeContext(os.Stdin)
		if err != nil {
			return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("read pipe context: %w", err))
		}
		pipeContext = ctx
	}
	discovered, _, err := agent.DiscoverLocalOllama()
	if err != nil {
		return fmt.Errorf("ollama discovery failed: %w. Start Ollama at http://127.0.0.1:11434/", err)
	}
	if len(discovered) == 0 {
		return fmt.Errorf("no local Ollama models discovered — start Ollama and pull a model (e.g. qwen2.5-coder)")
	}

	// Select the best model: prefer known tool-calling models, then first available.
	preferred := []string{"qwen2.5-coder", "llama3.3", "mistral", "codellama", "deepseek-coder"}
	selected := discovered[0].ID
	for _, pref := range preferred {
		for _, m := range discovered {
			if m.ID == pref || strings.HasPrefix(m.ID, pref+":") {
				selected = m.ID
				break
			}
		}
		if selected != discovered[0].ID {
			break
		}
	}

	if verboseOutput && !jsonOutput {
		fmt.Fprintf(os.Stderr, "[verbose] offline mode: using local Ollama model %s\n", shell.SanitizeForDisplay(selected))
		fmt.Fprintf(os.Stderr, "[verbose] prompt: %s\n", shell.SanitizeForDisplay(prompt))
	}

	sys, err := fingerprint.Fingerprint()
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("fingerprint: %w", err))
	}

	router, err := packs.NewRouter(lnta.EmbeddedPacks, "packs/*.md", userConfigDir)
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("load packs: %w", err))
	}
	packs.SetDefaultRouter(router)

	selectedPacks, err := router.SelectPacks(prompt, sys)
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("route: %w", err))
	}
	pack := selectedPacks[0]

	printEnvironmentWarnings(pack, sys)

	// Build an OpenAI-compatible client pointed at local Ollama (no API key needed).
	client, err := agent.NewOllamaClient(selected)
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("ollama client: %w", err))
	}

	runID := nextRunID()
	projectRoot, err := sandbox.ResolveProjectRoot(".")
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("resolve project root: %w", err))
	}
	exec := transport.NewLocalExecutor(runID, ".", pack.AllowedPaths, projectRoot)

	opts := []agent.Option{
		agent.WithRunID(runID),
		agent.WithCWD("."),
		agent.WithProjectRoot(projectRoot),
		agent.WithApprove(approveMutation("local")),
		agent.WithConfig(&agent.Config{Model: selected, BaseURL: ollamaBaseURL}),
		agent.WithDryRun(dryRunMode),
		agent.WithExecutor(exec),
		agent.WithPreparedRun(sys, pack),
	}
	observer, progress := runtimeObserver()
	if observer != nil {
		opts = append(opts, agent.WithObserver(observer))
	}
	if explainMode {
		opts = append(opts, agent.WithAllowedTools([]string{"inspect_system", "complete_task"}))
	}

	o := agent.New(client, router, opts...)

	ctx, cancel := agent.WithSignalCancellation()
	defer cancel()
	if progress != nil {
		progress.Start()
		defer progress.Close()
	}

	result, runErr := o.Run(ctx, prompt, pipeContext, commandOnly || jsonOutput)
	if progress != nil {
		progress.Close()
	}
	summary := o.RunSummary()

	exitCode := agent.DetermineExitCode(runErr, result, summary)
	o.SetExitCode(exitCode)
	summary = o.RunSummary()

	if jsonOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if summary != nil {
			_ = enc.Encode(summary)
		} else {
			_ = enc.Encode(map[string]interface{}{
				"run_id":    runID,
				"prompt":    prompt,
				"exit_code": exitCode,
				"error":     result,
			})
		}
		if exitCode != agent.ExitCodeSuccess {
			return agent.NewExitError(exitCode, runErr)
		}
		return nil
	}

	if runErr != nil {
		return agent.NewExitError(exitCode, runErr)
	}

	if !commandOnly {
		fmt.Println(renderResult(result, o.RunID(), pack))
	} else {
		cmd := extractVerifiedCommand(result)
		if cmd != "" {
			fmt.Println(cmd)
		}
	}

	if exitCode != agent.ExitCodeSuccess {
		return agent.NewExitError(exitCode, nil)
	}
	return nil
}

var packsCmd = &cobra.Command{
	Use:   "packs",
	Short: "Manage instruction packs",
}

var packsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List loaded instruction packs",
	RunE: func(cmd *cobra.Command, args []string) error {
		router, err := packs.NewRouter(lnta.EmbeddedPacks, "packs/*.md", userConfigDir)
		if err != nil {
			return fmt.Errorf("load packs: %w", err)
		}
		for _, p := range router.AllPacks() {
			fmt.Printf("%-32s %s\n", p.ID, p.Name)
		}
		return nil
	},
}

var packsValidateCmd = &cobra.Command{
	Use:   "validate [path]",
	Short: "Validate instruction pack syntax and structure",
	Long: `Validate instruction pack files for correct frontmatter, glob patterns,
required binaries, and executable context_cmd/verify_cmd commands.

If PATH is not provided, validates embedded packs.
If PATH is a directory, validates all *.md files in it.
If PATH is a file, validates that specific pack.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		config := packs.DefaultValidatorConfig()
		config.CheckBinaries, _ = cmd.Flags().GetBool("check-binaries")
		config.RunContextCmd, _ = cmd.Flags().GetBool("run-context-cmd")
		config.StrictMode, _ = cmd.Flags().GetBool("strict")

		var results []packs.ValidationResult
		var err error

		if len(args) == 0 {
			// Validate embedded packs
			results, err = packs.ValidateEmbeddedPacks(lnta.EmbeddedPacks, "packs/*.md", config)
			if err != nil {
				return fmt.Errorf("validate embedded packs: %w", err)
			}
		} else {
			path := args[0]
			info, err := os.Stat(path)
			if err != nil {
				return fmt.Errorf("stat %s: %w", path, err)
			}
			if info.IsDir() {
				results, err = packs.ValidateDirectory(path, config)
				if err != nil {
					return fmt.Errorf("validate directory: %w", err)
				}
			} else {
				result, err := packs.ValidatePack(path, config)
				if err != nil {
					return fmt.Errorf("validate pack: %w", err)
				}
				results = []packs.ValidationResult{result}
			}
		}

		jsonOutput, _ := cmd.Flags().GetBool("json")
		if jsonOutput {
			output, err := packs.FormatValidationResultsJSON(results)
			if err != nil {
				return fmt.Errorf("format JSON: %w", err)
			}
			fmt.Println(output)
		} else {
			fmt.Print(packs.FormatValidationResults(results, config))
		}

		// Exit non-zero if any pack is invalid (or, with --strict, has warnings).
		if packs.HasValidationFailures(results, config.StrictMode) {
			return fmt.Errorf("one or more packs failed validation")
		}

		return nil
	},
}

func init() {
	packsCmd.AddCommand(packsListCmd)
	packsCmd.AddCommand(packsValidateCmd)
}

func init() {
	packsValidateCmd.Flags().Bool("check-binaries", true, "Check if required_bins exist in PATH")
	packsValidateCmd.Flags().Bool("run-context-cmd", false, "Execute context_cmd in sandbox to validate (requires bwrap/Landlock)")
	packsValidateCmd.Flags().Bool("strict", false, "Treat warnings as errors and exit with non-zero code on validation failure")
	packsValidateCmd.Flags().Bool("json", false, "Output results as JSON")
}

func init() {
	undoCmd.Flags().BoolP("interactive", "i", false, "Launch interactive Time Machine TUI to select run to undo")
}

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Run system health and configuration diagnostics",
	Long: `Performs diagnostic checks on the LNTA environment including:
- LLM API configuration and connectivity
- Kernel sandbox status (bwrap, AppArmor, Landlock)
- Installed validator binaries`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runDoctor(cmd)
	},
	SilenceUsage:  true,
	SilenceErrors: true,
}

var doctorFix bool

func init() {
	doctorCmd.Flags().BoolVar(&doctorFix, "generate-apparmor", false, "Show safe guidance for Ubuntu's AppArmor bwrap policy")
}

var sandboxExecCmd = &cobra.Command{
	Use:    "__sandbox_exec",
	Short:  "Internal: Landlock sandbox executor (do not call directly)",
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		os.Exit(sandbox.LandlockExecMain())
		return nil
	},
	SilenceUsage:  true,
	SilenceErrors: true,
}

var restrictedExecCmd = &cobra.Command{
	Use:    "__restricted_exec",
	Short:  "Internal: process-group restricted executor (do not call directly)",
	Hidden: true,
	Run: func(cmd *cobra.Command, args []string) {
		os.Exit(sandbox.RestrictedExecMain())
	},
	SilenceUsage:  true,
	SilenceErrors: true,
}

var initCmd = &cobra.Command{
	Use:   "init <zsh|bash|fish>",
	Short: "Generate shell integration script for terminal prompt enhancement",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		shellName := args[0]
		script, err := shell.GenerateInitScript(shellName, lnta.Version)
		if err != nil {
			return fmt.Errorf("generate init script: %w", err)
		}
		fmt.Print(script)
		return nil
	},
}

var fixCmd = &cobra.Command{
	Use:   "fix",
	Short: "Automatically capture and attempt to fix the last failed command",
	RunE: func(cmd *cobra.Command, args []string) error {
		lastCmd := os.Getenv("_LNTA_LAST_CMD")
		lastExit := os.Getenv("_LNTA_LAST_EXIT")

		if lastCmd == "" || lastExit == "" {
			return agent.NewExitError(agent.ExitCodeGeneralError,
				fmt.Errorf("no previous command to fix; run a command first"))
		}

		// Parse exit code
		exitCode := 0
		_, _ = fmt.Sscanf(lastExit, "%d", &exitCode)

		// For now, we'll just run the standard prompt with a fix context
		// In the future, this could re-run in sandbox and construct FixContext
		fixPrompt := fmt.Sprintf("The command %q failed with exit code %d. Please diagnose and propose a fix.", lastCmd, exitCode)

		return runPrompt(cmd, []string{fixPrompt})
	},
}

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Run the MCP server (JSON-RPC 2.0 over stdio)",
	Long: `Start the Model Context Protocol (MCP) server over stdio.
This allows LNTA to be used as an MCP backend for tools like Claude Code, Cursor, or OpenCode.

The server exposes these tools:
- lnta_inspect_sandboxed: Execute read-only commands in a sandbox
- lnta_get_pack_runbook: Get an instruction pack by ID
- lnta_verify_task: Run a pack's verify_cmd with a target`,
	RunE: func(cmd *cobra.Command, args []string) error {
		server, err := mcp.NewServer(userConfigDir, lnta.EmbeddedPacks)
		if err != nil {
			return fmt.Errorf("create MCP server: %w", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Handle signals
		sigCtx, sigCancel := signal.NotifyContext(ctx, os.Interrupt)
		defer sigCancel()

		return server.Run(sigCtx)
	},
	SilenceUsage:  true,
	SilenceErrors: true,
}

func main() {
	// Kill any tracked child process groups on exit (Ctrl-C / cancellation)
	// so bwrap/ssh/mutate children cannot outlive the CLI (H5).
	defer sandbox.KillAllChildren()

	if err := rootCmd.Execute(); err != nil {
		var exitErr *agent.ExitError
		if errors.As(err, &exitErr) {
			if !jsonOutput && exitErr.Err != nil {
				fmt.Fprintln(os.Stderr, shell.SanitizeForDisplay(exitErr.Err.Error()))
			}
		} else if !jsonOutput {
			fmt.Fprintln(os.Stderr, shell.SanitizeForDisplay(err.Error()))
		}
		os.Exit(exitCodeForError(err))
	}
}

// exitCodeForError maps a command error to the process exit status.
func exitCodeForError(err error) int {
	var exitErr *agent.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.Code
	}
	return agent.ExitCodeGeneralError
}

var rootCmd = &cobra.Command{
	Use:   "lnta [prompt]",
	Short: "LNTA — Linux Natural-Language Terminal Assistant",
	Long: `LNTA grounds LLM actions in local system truth.

Use "lnta <prompt>" for one-shot execution.
Use "lnta --explain <prompt>" for Explain Mode (no state mutation possible).
Use "lnta --dry-run <prompt>" to inspect proposed diffs without writing.
Use "lnta chat" for an interactive multi-turn session.
Use "lnta undo [run_id]" to revert a previous run.
Use "lnta undo -i" to interactively select a run to undo.
Use "lnta sessions" to browse past runs in the Time Machine TUI.
Use "lnta init <zsh|bash|fish>" to generate shell integration.
Use "lnta fix" to automatically fix the last failed command.
Use "lnta models" to list configured remote models and auto-discovered local Ollama models.
Use "lnta --local <prompt>" to force 100% offline execution via the best detected local Ollama model.

Exit codes:
  0  Completed and verified
  1  General or execution error
  2  Verification failed
  3  User cancelled or approval denied
  4  Sandbox or environment error
  5  Blocked before completion
  6  Completed without verification

First run: use "lnta setup" to configure a provider, or "lnta --local <prompt>"
with a running Ollama instance. Run "lnta doctor" to diagnose setup issues.
Long tasks may use up to 12 model rounds by default; set max_turns in config.yaml
to a value from 1 to 24 when the task needs more tool-and-response cycles.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			// `lnta --local "<prompt>"`: cobra binds the prompt to the flag value.
			if localModelFlag != "" {
				return runLocalOllama(localModelFlag, commandOnly)
			}
			return cmd.Help()
		}
		return runPrompt(cmd, args)
	},
	SilenceUsage:  true,
	SilenceErrors: true,
	Args:          cobra.ArbitraryArgs,
}

func init() {
	home, _ := os.UserHomeDir()
	userConfigDir = filepath.Join(home, ".config", "lnta")
	rootCmd.PersistentFlags().StringVar(&userConfigDir, "config", userConfigDir,
		"user config directory (default ~/.config/lnta)")
	rootCmd.PersistentFlags().BoolVar(&explainMode, "explain", false,
		"Explain Mode: disables write_scoped_file and mutate_system so no state can be mutated")
	rootCmd.PersistentFlags().BoolVar(&dryRunMode, "dry-run", false,
		"Dry-run mode: print proposed file diffs and commands, block all writes")
	rootCmd.PersistentFlags().BoolVar(&verboseOutput, "verbose", false,
		"Show model, timing, token, and tool diagnostics")
	rootCmd.PersistentFlags().BoolVar(&commandOnly, "command-only", false,
		"Output only the verified command (for shell widgets)")
	rootCmd.Flags().BoolVar(&jsonOutput, "json", false,
		"Output structured RunSummary (plan, diffs, verification receipt, exit code) as clean JSON to stdout")
	rootCmd.PersistentFlags().StringVar(&sshTarget, "ssh", "",
		"Execute on remote host via SSH (format: user@host[:port])")
	rootCmd.PersistentFlags().StringVar(&localModelFlag, "local", "",
		"Force 100% offline execution via the best detected local Ollama model. "+
			"Optionally provide a prompt to run immediately with the local model.")

	rootCmd.PersistentPreRun = func(cmd *cobra.Command, args []string) {
		ui.ConfigureColorProfile(term.IsTerminal(os.Stdout.Fd()))
	}

	rootCmd.Version = lnta.Version
	rootCmd.SetVersionTemplate("LNTA version {{.Version}}\n")

	rootCmd.AddCommand(chatCmd)
	rootCmd.AddCommand(undoCmd)
	rootCmd.AddCommand(sessionsCmd)
	rootCmd.AddCommand(packsCmd)
	rootCmd.AddCommand(doctorCmd)
	rootCmd.AddCommand(initCmd)
	rootCmd.AddCommand(fixCmd)
	rootCmd.AddCommand(mcpCmd)
	rootCmd.AddCommand(modelsCmd)
	rootCmd.AddCommand(selfUpdateCmd)

	// Hidden command for Landlock sandbox self-re-exec
	rootCmd.AddCommand(sandboxExecCmd)
	rootCmd.AddCommand(restrictedExecCmd)
}

// runPrompt runs one-shot execution mode through the agent orchestrator.
func runPrompt(cmd *cobra.Command, args []string) error {
	prompt := strings.Join(args, " ")

	// --local forces 100% offline execution via the best detected local Ollama model.
	if localModelFlag != "" {
		return runLocalOllama(prompt, commandOnly)
	}

	// Detect pipe on stdin early
	stdinIsPipe := shell.IsStdinPipe()
	var pipeContext string
	if stdinIsPipe {
		ctx, _, err := shell.ReadPipeContext(os.Stdin)
		if err != nil {
			return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("read pipe context: %w", err))
		}
		pipeContext = ctx
	}

	sys, err := fingerprint.Fingerprint()
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("fingerprint: %w", err))
	}

	router, err := packs.NewRouter(lnta.EmbeddedPacks, "packs/*.md", userConfigDir)
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("load packs: %w", err))
	}
	packs.SetDefaultRouter(router)

	selected, err := router.SelectPacks(prompt, sys)
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("route: %w", err))
	}
	pack := selected[0]

	printEnvironmentWarnings(pack, sys)

	// Build the orchestrator backed by a real LLM client.
	cfg, err := agent.LoadConfigDir(userConfigDir)
	if err != nil {
		if errors.Is(err, agent.ErrNoAPIKey) || strings.Contains(err.Error(), "no LLM API key configured") {
			// Auto-launch interactive setup wizard if running interactively on a terminal
			if !jsonOutput && !commandOnly && !stdinIsPipe && term.IsTerminal(os.Stdin.Fd()) {
				fmt.Println("No API key configured. Starting interactive setup wizard...")
				if serr := runSetup(cmd); serr != nil {
					return serr
				}
				cfg, err = agent.LoadConfigDir(userConfigDir)
				if err != nil {
					return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("config error after setup: %w", err))
				}
			} else {
				return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("no LLM API key configured: run 'lnta setup' or set LNTA_API_KEY"))
			}
		} else {
			return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("config: %w", err))
		}
	}

	client, err := agent.NewOpenAIClient(cfg)
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("llm client: %w", err))
	}

	runID := nextRunID()
	projectRoot, err := sandbox.ResolveProjectRoot(".")
	if err != nil {
		return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("resolve project root: %w", err))
	}

	// Set up executor (local or SSH)
	var executor transport.TargetExecutor
	if sshTarget != "" {
		executor, err = transport.NewSSHExecutor(sshTarget, runID, ".")
		if err != nil {
			return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("create SSH executor: %w", err))
		}
		defer func() { _ = executor.Close() }()

		// Preflight: fingerprint remote host
		ctx := context.Background()
		if err := executor.Preflight(ctx); err != nil {
			return agent.NewExitError(agent.ExitCodeGeneralError, fmt.Errorf("SSH preflight: %w", err))
		}

		// Display remote fingerprint for user confirmation
		if fp := executor.RemoteFingerprint(); fp != nil && verboseOutput && !jsonOutput {
			fmt.Fprintf(os.Stderr, "[verbose] connected to %s (%s %s)\n", shell.SanitizeForDisplay(sshTarget), shell.SanitizeForDisplay(fp.OSRelease["ID"]), shell.SanitizeForDisplay(fp.OSRelease["VERSION_ID"]))
		}
	} else {
		executor = transport.NewLocalExecutor(runID, ".", pack.AllowedPaths, projectRoot)
	}

	// One approval function for every path (piped or interactive stdin).
	approveFn := approveMutation(executor.TargetID())

	opts := []agent.Option{
		agent.WithRunID(runID),
		agent.WithCWD("."),
		agent.WithProjectRoot(projectRoot),
		agent.WithApprove(approveFn),
		agent.WithConfig(cfg),
		agent.WithMaxTurns(cfg.MaxTurns),
		agent.WithDryRun(dryRunMode),
		agent.WithExecutor(executor),
		agent.WithPreparedRun(sys, pack),
	}
	observer, progress := runtimeObserver()
	if observer != nil {
		opts = append(opts, agent.WithObserver(observer))
	}
	if explainMode {
		// Explain Mode: physically remove write_scoped_file and mutate_system so
		// the model cannot mutate state at the harness level.
		opts = append(opts, agent.WithAllowedTools([]string{"inspect_system", "complete_task"}))
	}

	o := agent.New(client, router, opts...)

	ctx, cancel := agent.WithSignalCancellation()
	defer cancel()
	if progress != nil {
		progress.Start()
		defer progress.Close()
	}

	result, runErr := o.Run(ctx, prompt, pipeContext, commandOnly || jsonOutput)
	if progress != nil {
		progress.Close()
	}
	summary := o.RunSummary()

	// Determine deterministic exit code
	exitCode := agent.DetermineExitCode(runErr, result, summary)
	o.SetExitCode(exitCode)
	summary = o.RunSummary()

	// Trigger lightweight automatic storage garbage collection in background
	if cfg != nil {
		audit.AutoGC(cfg.GCMaxRuns, cfg.GCMaxMB)
	}

	if jsonOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if summary != nil {
			_ = enc.Encode(summary)
		} else {
			_ = enc.Encode(map[string]interface{}{
				"run_id":    runID,
				"prompt":    prompt,
				"exit_code": exitCode,
				"error":     result,
			})
		}
		if exitCode != agent.ExitCodeSuccess {
			return agent.NewExitError(exitCode, runErr)
		}
		return nil
	}

	if runErr != nil {
		return agent.NewExitError(exitCode, runErr)
	}

	if !commandOnly {
		fmt.Println(renderResult(result, o.RunID(), pack))
	} else {
		// In --command-only mode, extract and print only the verified command
		cmd := extractVerifiedCommand(result)
		if cmd != "" {
			fmt.Println(cmd)
		}
	}

	if exitCode != agent.ExitCodeSuccess {
		return agent.NewExitError(exitCode, nil)
	}
	return nil
}

// extractVerifiedCommand extracts the verified command from the result for --command-only mode.
func extractVerifiedCommand(result string) string {
	// The result should contain the verified command from complete_task
	lines := strings.Split(result, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "TASK_COMPLETE:") {
			// Shell widgets paste this into the command line: no control or
			// bidi characters may ride along.
			return strings.TrimSpace(shell.SanitizeForDisplay(strings.TrimPrefix(line, "TASK_COMPLETE:")))
		}
	}
	return ""
}

// nextRunID returns a unique run identifier for this invocation.
func nextRunID() string {
	return fmt.Sprintf("run-%s-%d", time.Now().UTC().Format("20060102T150405.000000000"), runIDSequence.Add(1))
}

// renderResult renders the orchestrator outcome and a Verification Receipt.
func renderResult(result string, runID string, pack packs.Pack) string {
	var b strings.Builder

	status := ui.ReceiptFailed
	changedPaths := []string{}
	var results []ui.VerificationResult

	if strings.HasPrefix(result, "TASK_COMPLETE:") {
		status = ui.ReceiptCompleted
		for _, line := range strings.Split(result, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "verified_targets:") {
				targets := strings.TrimSpace(strings.TrimPrefix(line, "verified_targets:"))
				if targets != "" {
					changedPaths = strings.Split(targets, ",")
					for i := range changedPaths {
						changedPaths[i] = shell.SanitizeForDisplay(strings.TrimSpace(changedPaths[i]))
					}
				}
			}
		}
		results = append(results, ui.VerificationResult{
			Command:  shell.SanitizeForDisplay(pack.VerifyCmd),
			ExitCode: 0,
			Output:   "verification gate passed",
		})
	} else if strings.HasPrefix(result, "TASK_COMPLETE_UNVERIFIED:") {
		status = ui.ReceiptUnverified
	} else if strings.HasPrefix(result, "TASK_BLOCKED:") || strings.HasPrefix(result, "INSPECT_BLOCKED:") {
		status = ui.ReceiptBlocked
	} else if strings.Contains(result, "HARNESS_VERIFICATION_FAILED") || strings.Contains(result, "HARNESS_VERIFICATION_UNAVAILABLE") {
		status = ui.ReceiptFailed
		exitCode := 1
		outputMsg := "verification gate failed"
		for _, line := range strings.Split(result, "\n") {
			if idx := strings.Index(line, "verify_cmd exited "); idx != -1 {
				var code int
				if n, _ := fmt.Sscanf(line[idx:], "verify_cmd exited %d", &code); n == 1 {
					exitCode = code
				}
			}
		}
		results = append(results, ui.VerificationResult{
			Command:  shell.SanitizeForDisplay(pack.VerifyCmd),
			ExitCode: exitCode,
			Output:   outputMsg,
		})
	}

	width, _, widthErr := term.GetSize(os.Stdout.Fd())
	if widthErr != nil || width < 24 {
		width = 80
	}
	color := term.IsTerminal(os.Stdout.Fd()) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	answer := shell.SanitizeForDisplay(resultSummaryForDisplay(result))
	renderedAnswer, renderErr := ui.RenderMarkdown(answer, width-4, color)
	if renderErr != nil {
		renderedAnswer = answer
	}
	b.WriteString(titleStyle.Render("Result"))
	b.WriteString("\n")
	b.WriteString(renderedAnswer)
	b.WriteString("\n\n")
	b.WriteString(ui.VerificationReceiptWidth(status, shell.SanitizeForDisplay(runID), changedPaths, results, width))
	b.WriteString("\n")
	b.WriteString(mutedStyle.Render("Hint: Run 'lnta undo <run_id>' to revert a previous run."))
	return b.String()
}

func resultSummaryForDisplay(result string) string {
	for _, prefix := range []string{"TASK_COMPLETE:", "TASK_COMPLETE_UNVERIFIED:", "TASK_BLOCKED:", "INSPECT_BLOCKED:"} {
		if strings.HasPrefix(result, prefix) {
			lines := strings.Split(strings.TrimSpace(strings.TrimPrefix(result, prefix)), "\n")
			var summary []string
			for _, line := range lines {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "verified_targets:") ||
					strings.HasPrefix(trimmed, "verification_notes:") ||
					strings.HasPrefix(trimmed, "verification_status:") {
					break
				}
				summary = append(summary, line)
			}
			return strings.TrimSpace(strings.Join(summary, "\n"))
		}
	}
	return result
}

// approveMutation is the single mutate_system approval callback for every
// invocation path (piped or interactive stdin). It renders a high-visibility
// huh.Confirm on /dev/tty showing the exact target, command, cwd, and risk
// level, with all display text sanitized against control-char and bidi
// spoofing. On any error (including no controlling terminal / CI) it denies.
func approveMutation(target string) agent.ApproveFunc {
	return func(command, cwd, riskLevel, reason string) bool {
		reasonText := shell.SanitizeForDisplay(reason)
		if riskLevel != "write" {
			// One line, bounded: newlines could fake "command:" lines and a very
			// long reason could scroll the real command out of view.
			reasonText = strings.Join(strings.Fields(reasonText), " ")
			if r := []rune(reasonText); len(r) > 400 {
				reasonText = string(r[:400]) + "…"
			}
		}
		desc := fmt.Sprintf("target:  %s\ncommand: %s\ncwd:     %s\nreason:  %s",
			target,
			shell.SanitizeForDisplay(command),
			shell.SanitizeForDisplay(cwd),
			reasonText,
		)
		if riskLevel == "write" {
			ok, err := shell.ConfirmWithTTY("write_scoped_file", desc)
			if err != nil {
				fmt.Fprintf(os.Stderr, "approval error: %v\n", err)
				return false
			}
			return ok
		}
		{
			challenge := sandbox.GenerateChallengeCode()
			ok, err := shell.ConfirmChallengeWithTTY(fmt.Sprintf("mutate_system (%s risk)", riskLevel), desc, challenge)
			if err != nil {
				fmt.Fprintf(os.Stderr, "approval error: %v\n", err)
				return false
			}
			return ok
		}
	}
}

// snapshotRoot mirrors sandbox.snapshotRoot (unexported) so the CLI can list runs.
func snapshotRoot() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".local", "share", "lnta", "snapshots")
	}
	return filepath.Join(home, ".local", "share", "lnta", "snapshots")
}

// hasRollbackData reports whether a run directory holds something to undo
// (a local manifest or a remote snapshot), so a later read-only run does not
// become the "most recent run" that `lnta undo` reverts as a no-op.
func hasRollbackData(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err == nil {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "remote_") {
			return true
		}
	}
	return false
}

// latestRunID returns the most recent run snapshot directory name, or "".
func latestRunID() string {
	root := snapshotRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	var latest string
	for _, e := range entries {
		if !e.IsDir() || !hasRollbackData(filepath.Join(root, e.Name())) {
			continue
		}
		if e.Name() > latest {
			latest = e.Name()
		}
	}
	return latest
}

// runChat starts an interactive multi-turn REPL.
func runChat() error {
	if sshTarget != "" || localModelFlag != "" {
		return agent.NewExitError(agent.ExitCodeGeneralError,
			fmt.Errorf("chat mode does not support --ssh or --local; refusing to run on a different target than requested"))
	}
	session, err := newChatSession()
	if err != nil {
		return err
	}
	fmt.Println("LNTA interactive chat. Type your prompt, or 'exit'/'quit' to leave.")
	fmt.Println("Commands: /help | /undo <run_id> | /packs | /reset | /exit")
	fmt.Println()
	var promptHistory []string
	var conversation []agent.ConversationTurn
	for {
		input, err := ui.ReadChatPrompt(promptHistory)
		if errors.Is(err, ui.ErrChatPromptCanceled) {
			fmt.Println()
			return nil
		}
		if err != nil {
			return err
		}
		input = strings.TrimSpace(input)
		if input == "" {
			continue
		}
		promptHistory = append(promptHistory, input)
		if len(promptHistory) > 100 {
			promptHistory = append([]string(nil), promptHistory[len(promptHistory)-100:]...)
		}
		if input == "/exit" || input == "exit" || input == "quit" {
			fmt.Println("goodbye.")
			return nil
		}
		if input == "/help" {
			fmt.Println("Chat commands:")
			fmt.Println("  /help          Show this help")
			fmt.Println("  /undo <run_id> Restore the snapshot from a run")
			fmt.Println("  /packs         List available instruction packs")
			fmt.Println("  /reset         Clear conversation context")
			fmt.Println("  /exit          Leave chat (Ctrl+C also cancels the current prompt)")
			fmt.Println("Use Up/Down to recall prompts from this session.")
			continue
		}
		if input == "/packs" {
			router, rerr := packs.NewRouter(lnta.EmbeddedPacks, "packs/*.md", userConfigDir)
			if rerr != nil {
				fmt.Printf("load packs: %s\n", safeDiagnostic(rerr.Error(), 512))
				continue
			}
			for _, p := range router.AllPacks() {
				fmt.Printf("  %-32s %s\n", p.ID, p.Name)
			}
			continue
		}
		if input == "/reset" {
			conversation = nil
			fmt.Println("conversation context reset")
			continue
		}
		if input == "/undo" {
			fmt.Println("usage: /undo <run_id>")
			continue
		}
		if strings.HasPrefix(input, "/undo ") {
			runID := strings.TrimSpace(strings.TrimPrefix(input, "/undo"))
			if runID != filepath.Base(runID) || runID == "." || runID == ".." {
				fmt.Printf("undo failed: invalid run id %q\n", safeDiagnostic(runID, 128))
				continue
			}
			if _, serr := os.Stat(filepath.Join(snapshotRoot(), runID)); serr != nil {
				fmt.Printf("undo failed: no snapshot for run %q\n", safeDiagnostic(runID, 128))
				continue
			}
			if err := sandbox.RollbackRun(runID); err != nil {
				fmt.Printf("undo failed: %s\n", safeDiagnostic(err.Error(), 512))
			} else {
				fmt.Printf("undone run %q\n", safeDiagnostic(runID, 128))
			}
			continue
		}
		result, historyBudget, err := runPromptArgsWithHistory(session, input, conversation)
		if err != nil {
			fmt.Printf("error: %s\n", safeDiagnostic(err.Error(), 512))
		} else if strings.HasPrefix(result, "TASK_COMPLETE:") || strings.HasPrefix(result, "TASK_COMPLETE_UNVERIFIED:") {
			conversation = append(conversation, agent.ConversationTurn{User: input, Assistant: result})
			conversation = agent.BoundConversationHistory(conversation, historyBudget)
		}
		fmt.Println()
	}
}

type chatSession struct {
	router *packs.Router
	cfg    *agent.Config
	client agent.LLMClient
}

func newChatSession() (*chatSession, error) {
	router, err := packs.NewRouter(lnta.EmbeddedPacks, "packs/*.md", userConfigDir)
	if err != nil {
		return nil, fmt.Errorf("load packs: %w", err)
	}
	cfg, err := agent.LoadConfigDir(userConfigDir)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	client, err := agent.NewOpenAIClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("llm client: %w", err)
	}
	packs.SetDefaultRouter(router)
	return &chatSession{router: router, cfg: cfg, client: client}, nil
}

// runPromptArgsWithHistory runs one prompt with bounded session context.
func runPromptArgsWithHistory(session *chatSession, prompt string, history []agent.ConversationTurn) (string, int, error) {
	sys, err := fingerprint.Fingerprint()
	if err != nil {
		return "", 0, fmt.Errorf("fingerprint: %w", err)
	}
	selected, err := session.router.SelectPacks(prompt, sys)
	if err != nil {
		return "", 0, fmt.Errorf("route: %w", err)
	}
	pack := selected[0]

	printEnvironmentWarnings(pack, sys)
	cfg := session.cfg
	client := session.client
	runID := nextRunID()
	projectRoot, err := sandbox.ResolveProjectRoot(".")
	if err != nil {
		return "", 0, fmt.Errorf("resolve project root: %w", err)
	}
	// Without an executor carrying the pack's allowed_paths every
	// write_scoped_file call would be refused.
	executor := transport.NewLocalExecutor(runID, ".", pack.AllowedPaths, projectRoot)
	opts := []agent.Option{
		agent.WithRunID(runID),
		agent.WithCWD("."),
		agent.WithProjectRoot(projectRoot),
		agent.WithApprove(approveMutation("local")),
		agent.WithConfig(cfg),
		agent.WithMaxTurns(cfg.MaxTurns),
		agent.WithDryRun(dryRunMode),
		agent.WithExecutor(executor),
		agent.WithConversationHistory(history, cfg.MaxTokens),
		agent.WithPreparedRun(sys, pack),
	}
	observer, progress := runtimeObserver()
	if observer != nil {
		opts = append(opts, agent.WithObserver(observer))
	}
	if explainMode {
		// Explain Mode promises no state mutation: honour it in chat too.
		opts = append(opts, agent.WithAllowedTools([]string{"inspect_system", "complete_task"}))
	}
	o := agent.New(client, session.router, opts...)
	ctx, cancel := agent.WithSignalCancellation()
	defer cancel()
	if progress != nil {
		progress.Start()
		defer progress.Close()
	}
	result, err := o.Run(ctx, prompt, "", false)
	if progress != nil {
		progress.Close()
	}
	if err != nil {
		o.SetExitCode(agent.DetermineExitCode(err, result, o.RunSummary()))
		return "", cfg.MaxTokens, fmt.Errorf("run: %w", err)
	}
	code := agent.DetermineExitCode(nil, result, o.RunSummary())
	o.SetExitCode(code)
	fmt.Println(renderResult(result, o.RunID(), pack))
	return result, cfg.MaxTokens, nil
}

// doctorClass states how a doctor check affects the process exit status.
type doctorClass int

const (
	// doctorRequired failures make `lnta doctor` exit nonzero.
	doctorRequired doctorClass = iota
	// doctorOptional failures are reported as WARN and never change the exit status.
	doctorOptional
	// doctorInformational results are reported as INFO and never change the exit status.
	doctorInformational
)

// doctorCheck is one diagnostic. sandbox marks the check whose failure maps to
// the documented sandbox/environment exit code.
type doctorCheck struct {
	name    string
	class   doctorClass
	sandbox bool
	fn      func() error
}

// doctorResult is the single record of a check outcome. The per-check output,
// the summary line, and the exit error are all derived from a []doctorResult.
type doctorResult struct {
	check doctorCheck
	err   error
}

var doctorChecksOverride []doctorCheck

func doctorChecks() []doctorCheck {
	if doctorChecksOverride != nil {
		return doctorChecksOverride
	}
	return []doctorCheck{
		{name: "LLM Configuration", class: doctorRequired, fn: checkLLMConfig},
		{name: "LLM Connectivity", class: doctorRequired, fn: checkLLMConnectivity},
		{name: "Kernel Sandbox", class: doctorRequired, sandbox: true, fn: checkKernelSandbox},
		{name: "Validator Binaries", class: doctorRequired, fn: checkValidators},
		{name: "Recommended Validators", class: doctorOptional, fn: checkRecommendedValidators},
	}
}

func runDoctor(cmd *cobra.Command) error {
	if doctorFix {
		fmt.Println(generateAppArmorProfile())
		return nil
	}
	return runDoctorChecks(os.Stdout, doctorChecks(), verboseOutput)
}

// runDoctorChecks runs checks in order, prints their status to w, and returns
// an error carrying every required failure (nil when all required checks
// pass). verbose only affects presentation, never the returned error.
func runDoctorChecks(w io.Writer, checks []doctorCheck, verbose bool) error {
	_, _ = fmt.Fprintln(w, titleStyle.Render("## LNTA Doctor"))
	_, _ = fmt.Fprintln(w)

	results := make([]doctorResult, 0, len(checks))
	for _, c := range checks {
		_, _ = fmt.Fprintf(w, "  %s %s... ", labelStyle.Render("▶"), c.name)
		err := c.fn()
		results = append(results, doctorResult{check: c, err: err})
		if err == nil {
			_, _ = fmt.Fprintln(w, labelStyle.Render("OK"))
			continue
		}
		_, _ = fmt.Fprintln(w, mutedStyle.Render(doctorStatusLabel(c.class)))
		if verbose {
			_, _ = fmt.Fprintf(w, "    %s\n", mutedStyle.Render(err.Error()))
		}
	}

	summary, exitErr := summarizeDoctor(results, verbose)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, summary)
	return exitErr
}

func doctorStatusLabel(class doctorClass) string {
	switch class {
	case doctorOptional:
		return "WARN"
	case doctorInformational:
		return "INFO"
	default:
		return "FAIL"
	}
}

// summarizeDoctor derives the user-facing summary and the exit error from the
// recorded results. It is the only place that decides pass/fail.
func summarizeDoctor(results []doctorResult, verbose bool) (string, error) {
	var requiredErrs []error
	sandboxFailed := false
	notices := 0
	for _, r := range results {
		if r.err == nil {
			continue
		}
		if r.check.class != doctorRequired {
			notices++
			continue
		}
		if r.check.sandbox {
			sandboxFailed = true
			requiredErrs = append(requiredErrs, fmt.Errorf("%s: required confined sandbox capability unavailable: %w", r.check.name, r.err))
			continue
		}
		requiredErrs = append(requiredErrs, fmt.Errorf("%s: %w", r.check.name, r.err))
	}

	if len(requiredErrs) == 0 {
		if notices == 0 {
			return labelStyle.Render("All checks passed"), nil
		}
		return labelStyle.Render("All required checks passed") +
			mutedStyle.Render(fmt.Sprintf(" (%d optional check(s) reported warnings)", notices)), nil
	}

	hint := ""
	if !verbose {
		hint = " — run with --verbose for details"
	}
	summary := mutedStyle.Render(fmt.Sprintf("%d required check(s) failed%s", len(requiredErrs), hint))
	code := agent.ExitCodeGeneralError
	if sandboxFailed {
		code = agent.ExitCodeSandboxError
	}
	return summary, agent.NewExitError(code, errors.Join(requiredErrs...))
}

func checkLLMConfig() error {
	cfg, err := agent.LoadConfigDir(userConfigDir)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	isOllama := strings.Contains(cfg.BaseURL, "11434")
	if cfg.APIKey == "" && !isOllama {
		return errors.New("LNTA_API_KEY not set")
	}
	if cfg.BaseURL == "" {
		return errors.New("LNTA_BASE_URL not set")
	}
	if verboseOutput {
		fmt.Printf("    API Key: %s\n", doctorKeyDisplay(cfg.APIKey))
		fmt.Printf("    Base URL: %s\n", cfg.BaseURL)
		fmt.Printf("    Model: %s\n", cfg.Model)
	}
	return nil
}

func doctorKeyDisplay(apiKey string) string {
	if apiKey == "" {
		return "(none/local)"
	}
	return "configured"
}

func checkLLMConnectivity() error {
	cfg, err := agent.LoadConfigDir(userConfigDir)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	isOllama := strings.Contains(cfg.BaseURL, "11434")
	if (cfg.APIKey == "" && !isOllama) || cfg.BaseURL == "" {
		return errors.New("API key or base URL not configured")
	}

	// Quick HTTP request to check endpoint reachability
	client := &http.Client{Timeout: 5 * time.Second}
	targetURL := strings.TrimSuffix(cfg.BaseURL, "/") + "/models"
	if isOllama {
		targetURL = "http://127.0.0.1:11434/api/tags"
	}
	req, err := http.NewRequest("GET", targetURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", cfg.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("API returned status %d", resp.StatusCode)
	}
	if verboseOutput {
		fmt.Printf("    Endpoint: %s (status %d)\n", cfg.BaseURL, resp.StatusCode)
	}
	return nil
}

func checkKernelSandbox() error {
	probe, probeErr := sandbox.ProbeBwrap(3 * time.Second)
	if verboseOutput {
		if probe.Path == "" {
			fmt.Println("    bwrap: not found in PATH")
		} else {
			fmt.Printf("    bwrap: %s\n", probe.Path)
		}
		fmt.Printf("    bwrap probe duration: %s\n", probe.Duration.Round(time.Millisecond))
		if probe.ExitStatus >= 0 {
			fmt.Printf("    bwrap probe exit status: %d\n", probe.ExitStatus)
		}
		if probe.TimedOut {
			fmt.Println("    bwrap probe: timed out")
		}
		if probe.Stderr != "" {
			fmt.Printf("    bwrap stderr: %s\n", probe.Stderr)
		}
		if probe.AppArmor != "" {
			fmt.Printf("    AppArmor label inside sandbox: %s\n", probe.AppArmor)
		}
	}

	apparmorRestrict, err := readSysctl("kernel.apparmor_restrict_unprivileged_userns")
	if err == nil && verboseOutput {
		fmt.Printf("    kernel.apparmor_restrict_unprivileged_userns: %s\n", apparmorRestrict)
	}
	usernsClone, usernsErr := readSysctl("kernel.unprivileged_userns_clone")
	usernsMax, usernsMaxErr := readSysctl("user.max_user_namespaces")
	profiles, profileErr := readAppArmorProfiles()
	if verboseOutput {
		if usernsErr == nil {
			fmt.Printf("    kernel.unprivileged_userns_clone: %s\n", usernsClone)
		}
		if usernsMaxErr == nil {
			fmt.Printf("    user.max_user_namespaces: %s\n", usernsMax)
		}
		if profileErr != nil {
			fmt.Printf("    AppArmor profile list: unavailable (%v)\n", profileErr)
		} else {
			fmt.Printf("    loaded bwrap-related profiles: %s\n", strings.Join(profiles, ", "))
		}
	}
	landlockErr := sandbox.ProbeLandlockExecution(3 * time.Second)
	if verboseOutput {
		if landlockErr != nil {
			fmt.Printf("    Landlock execution probe: unavailable (%v)\n", landlockErr)
		} else {
			fmt.Printf("    Landlock execution probe: operational\n")
		}
		if probeErr == nil && probe.AppArmor != "" {
			fmt.Printf("    Bubblewrap AppArmor attachment: %s\n", bwrapAttachmentStatus(probe.AppArmor))
		}
	}
	_, status, backendErr := selectSandboxBackend(probe, probeErr, landlockErr)
	if backendErr != nil {
		bwrapDiagnosis := "operational"
		if probeErr != nil {
			bwrapDiagnosis = diagnoseBwrapProbe(probe, probeErr, apparmorRestrict, usernsClone, usernsErr, usernsMax, usernsMaxErr, profiles, profileErr).Error()
		}
		if strings.Contains(status, "cannot be determined") {
			return fmt.Errorf("%s (Bubblewrap: %v; Landlock: %v)", status, probeErr, landlockErr)
		}
		return fmt.Errorf("%s (Bubblewrap: %s; Landlock: %v)", status, bwrapDiagnosis, landlockErr)
	}
	if verboseOutput {
		fmt.Printf("    %s\n", status)
	}
	return nil
}

func selectSandboxBackend(probe sandbox.BwrapProbe, bwrapErr, landlockErr error) (backend, status string, err error) {
	if bwrapErr == nil {
		return string(sandbox.BackendBwrap), "Bubblewrap available and operational", nil
	}
	if landlockErr == nil {
		return string(sandbox.BackendLandlock), "Bubblewrap unavailable; Landlock fallback operational", nil
	}
	knownBwrapFailure := errors.Is(bwrapErr, sandbox.ErrBwrapNotFound) || errors.Is(bwrapErr, sandbox.ErrBwrapBlocked) || errors.Is(bwrapErr, sandbox.ErrSecretScanIncomplete) || probe.TimedOut || probe.ExitStatus >= 0
	knownLandlockFailure := errors.Is(landlockErr, sandbox.ErrLandlockUnavailable) || errors.Is(landlockErr, sandbox.ErrLandlockExecutionProbe)
	if knownBwrapFailure && knownLandlockFailure {
		return "", "neither supported confined backend is operational", fmt.Errorf("sandbox unavailable")
	}
	return "", "sandbox backend availability cannot be determined reliably", fmt.Errorf("probe result is indeterminate")
}

func bwrapAttachmentStatus(label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		return "not observed"
	}
	if strings.HasPrefix(label, "unconfined") {
		return "no confined label observed (" + label + ")"
	}
	return "confined label observed (" + label + ")"
}

func readAppArmorProfiles() ([]string, error) {
	data, err := os.ReadFile("/sys/kernel/security/apparmor/profiles")
	if err != nil {
		return nil, err
	}
	var profiles []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && strings.Contains(strings.ToLower(line), "bwrap") {
			profiles = append(profiles, line)
		}
	}
	return profiles, nil
}

func diagnoseBwrapProbe(probe sandbox.BwrapProbe, probeErr error, apparmorRestrict, usernsClone string, usernsErr error, usernsMax string, usernsMaxErr error, profiles []string, profileErr error) error {
	switch {
	case errors.Is(probeErr, sandbox.ErrBwrapNotFound):
		return fmt.Errorf("bwrap is missing from PATH; install the distribution's bubblewrap package: %w", probeErr)
	case errors.Is(probeErr, sandbox.ErrSecretScanIncomplete):
		return fmt.Errorf("project credential masking could not be established; sandbox execution is refused. LNTA scans the whole Git repository that contains the current directory without following symlinks. Run lnta from a directory outside that repository, or remove or replace the symlinks and unreadable entries named below: %w", probeErr)
	case probe.TimedOut:
		return fmt.Errorf("bwrap probe timed out after %s; check system load and kernel logs: %w", probe.Duration.Round(time.Millisecond), probeErr)
	case usernsErr == nil && strings.TrimSpace(usernsClone) == "0":
		return fmt.Errorf("unprivileged user namespaces are disabled by kernel.unprivileged_userns_clone=0; probe stderr: %q: %w", probe.Stderr, probeErr)
	case usernsMaxErr == nil && strings.TrimSpace(usernsMax) == "0":
		return fmt.Errorf("user namespaces are disabled by user.max_user_namespaces=0; probe stderr: %q: %w", probe.Stderr, probeErr)
	case hasAppArmorDenial(probe.Stderr):
		return fmt.Errorf("bubblewrap probe stderr contains an explicit AppArmor denial: %q: %w", probe.Stderr, probeErr)
	default:
		detail := fmt.Sprintf("bwrap sandbox initialization failed (exit %d)", probe.ExitStatus)
		if probe.Stderr != "" {
			detail += fmt.Sprintf("; stderr: %q", probe.Stderr)
		}
		if strings.TrimSpace(apparmorRestrict) == "1" {
			detail += "; AppArmor restricts unprivileged user namespaces, but that sysctl alone does not identify this failure"
		}
		if profileErr != nil {
			detail += "; loaded AppArmor profile state is not readable here; inspect with sudo aa-status and sudo journalctl -k --since today | grep -i apparmor"
		} else if len(profiles) == 0 {
			detail += "; no bwrap-related profile appears in the readable kernel profile list; this alone does not prove AppArmor caused the failure"
		} else {
			detail += fmt.Sprintf("; loaded bwrap-related profiles: %s", strings.Join(profiles, ", "))
		}
		return fmt.Errorf("%s: %w", detail, probeErr)
	}
}

func hasAppArmorDenial(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, `apparmor="denied"`) || strings.Contains(lower, "apparmor denied")
}

func checkValidators() error {
	required := []string{
		"desktop-file-validate",
		"systemd-analyze",
		"ss",
	}
	var missing []string
	for _, v := range required {
		if _, err := exec.LookPath(v); err != nil {
			missing = append(missing, v)
		} else if verboseOutput {
			fmt.Printf("    %s: found\n", v)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required validators: %s", strings.Join(missing, ", "))
	}
	return nil
}

// checkRecommendedValidators reports missing optional tooling. It is classified
// doctorOptional, so a failure here never changes the exit status.
func checkRecommendedValidators() error {
	recommended := []string{
		"ufw",
		"shellcheck",
	}
	var missing []string
	for _, v := range recommended {
		if _, err := exec.LookPath(v); err != nil {
			missing = append(missing, v)
		} else if verboseOutput {
			fmt.Printf("    %s: found\n", v)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("recommended validators not found: %s", strings.Join(missing, ", "))
	}
	return nil
}

func readSysctl(key string) (string, error) {
	data, err := os.ReadFile("/proc/sys/" + strings.ReplaceAll(key, ".", "/"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func generateAppArmorProfile() string {
	return "LNTA does not generate or install an AppArmor profile.\n\n" +
		"On Ubuntu, inspect the distribution-owned Bubblewrap policy and its loaded state with:\n" +
		"  sudo aa-status\n" +
		"  sudo journalctl -k --since today | grep -i apparmor\n\n" +
		"Check LNTA's production-equivalent Bubblewrap probe and captured stderr with:\n" +
		"  lnta doctor --verbose\n\n" +
		"Do not write this output to /etc/apparmor.d/bwrap or replace Ubuntu's " +
		"bwrap-userns-restrict policy. The sysctl value alone does not establish why a probe failed.\n"
}
