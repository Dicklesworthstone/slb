// Package cli implements the run command.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Dicklesworthstone/slb/internal/config"
	"github.com/Dicklesworthstone/slb/internal/core"
	"github.com/Dicklesworthstone/slb/internal/db"
	"github.com/Dicklesworthstone/slb/internal/output"
	"github.com/spf13/cobra"
)

var (
	flagRunReason         string
	flagRunExpectedEffect string
	flagRunGoal           string
	flagRunSafety         string
	flagRunTimeout        int
	flagRunYield          bool
	flagRunAttachFile     []string
	flagRunAttachContext  []string
	flagRunAttachScreen   []string
)

func init() {
	runCmd.Flags().StringVar(&flagRunReason, "reason", "", "reason/justification for the command (required for dangerous commands)")
	runCmd.Flags().StringVar(&flagRunExpectedEffect, "expected-effect", "", "expected effect of the command")
	runCmd.Flags().StringVar(&flagRunGoal, "goal", "", "goal this command helps achieve")
	runCmd.Flags().StringVar(&flagRunSafety, "safety", "", "safety argument (why this is safe to run)")
	runCmd.Flags().IntVar(&flagRunTimeout, "timeout", 300, "timeout in seconds to wait for approval")
	runCmd.Flags().BoolVar(&flagRunYield, "yield", false, "yield to background if approval is needed")
	runCmd.Flags().StringSliceVar(&flagRunAttachFile, "attach-file", nil, "attach file content as context")
	runCmd.Flags().StringSliceVar(&flagRunAttachContext, "attach-context", nil, "run a command allowed by current SAFE policy and attach its output")
	runCmd.Flags().StringSliceVar(&flagRunAttachScreen, "attach-screenshot", nil, "attach screenshot/image file")

	rootCmd.AddCommand(runCmd)
}

var runCmd = &cobra.Command{
	Use:   "run <command>",
	Short: "Run a command with approval if required",
	Long: `Run a command atomically with approval handling.

This is the primary command for executing dangerous commands with SLB.
The default independent policy refuses local approvals. Explicitly configure
general.approval_policy = "same_host" to use low-assurance local peer review;
these reviews are not independently authenticated authorization.

Flow:
1. Classify the command by risk tier
2. If SAFE: execute immediately
3. If DANGEROUS/CRITICAL: create request, block, wait for approval
4. If approved: execute in caller's shell environment
5. If rejected/timeout: exit 1 with error

The command inherits the caller's environment and working directory.

--attach-context executes only commands entirely allowed by current SAFE policy,
after validating the requester and project. Unknown or review-required context
commands must go through 'slb run'; attach their saved output with --attach-file.

Examples:
  slb run "rm -rf ./build" --reason "Clean build artifacts"
  slb run "git push --force" --reason "Rewrite history" --safety "Branch is not shared"
  slb run "kubectl delete deployment nginx" --reason "Removing unused deployment"`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		finish, err := beginRequestCommand(cmd)
		if err != nil {
			return err
		}
		defer finish()
		command := args[0]
		waitTimeout, err := approvalWaitDuration(flagRunTimeout)
		if err != nil {
			return err
		}

		if flagSessionID == "" {
			return fmt.Errorf("--session-id is required")
		}

		project, err := projectPath()
		if err != nil {
			return err
		}

		cfg, err := config.Load(config.LoadOptions{
			ProjectDir: project,
			ConfigPath: flagConfig,
		})
		if err != nil {
			return fmt.Errorf("loading config: %w", err)
		}

		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("capturing command working directory: %w", err)
		}

		database, err := GetDB()
		if err != nil {
			return err
		}
		dbConn, err := db.OpenAndMigrate(database)
		if err != nil {
			return fmt.Errorf("opening database: %w", err)
		}
		defer dbConn.Close()

		out := output.New(output.Format(GetOutput()))

		// Collect attachments from flags
		attachments, err := CollectAttachments(cmd.Context(), AttachmentFlags{
			Files:       flagRunAttachFile,
			Contexts:    flagRunAttachContext,
			Screenshots: flagRunAttachScreen,
		}, &AttachmentCommandScope{Database: dbConn, ProjectPath: project,
			WorkingDirectory: cwd, SessionID: flagSessionID, ConfigPath: flagConfig})
		if err != nil {
			return writeError(cmd, out, "attachment_error", command, err)
		}
		if len(flagRunAttachContext) > 0 {
			// Context programs may change configuration. Admission must use
			// the policy visible after evidence collection has finished.
			cfg, err = config.Load(config.LoadOptions{ProjectDir: project, ConfigPath: flagConfig})
			if err != nil {
				return writeError(cmd, out, "config_failed", command, fmt.Errorf("reloading config after context collection: %w", err))
			}
		}

		// Merge project patterns before admission rather than classifying
		// against builtins alone. The SAFE launch boundary independently
		// reloads policy and session identity immediately before execution.
		if _, err := loadCustomPatternsIntoDefaultEngine(); err != nil {
			return writeError(cmd, out, "custom_patterns_failed", command, err)
		}

		// Step 1: Classify and create request using config-derived limits and notifiers
		rl := core.NewRateLimiter(dbConn, toRateLimitConfig(cfg))
		creator := core.NewRequestCreator(dbConn, rl, nil, toRequestCreatorConfig(cfg))
		result, err := submitRequestWithCapacity(cmd, creator, core.CreateRequestOptions{
			SessionID: flagSessionID,
			Command:   command,
			Cwd:       cwd,
			Shell:     true, // run always uses shell
			Justification: core.Justification{
				Reason:         flagRunReason,
				ExpectedEffect: flagRunExpectedEffect,
				Goal:           flagRunGoal,
				SafetyArgument: flagRunSafety,
			},
			Attachments: attachments,
			ProjectPath: project,
		})
		if err != nil {
			return writeRequestAdmissionError(cmd, err)
		}

		// Step 2: If SAFE, execute immediately
		if result.Skipped {
			exitCode, err := runSafeCommandChecked(cmd, out, dbConn, command, cwd, project)
			if err != nil {
				return err
			}
			if exitCode != 0 {
				return commandExitError{code: exitCode}
			}
			return nil
		}

		request := result.Request
		if !executionOutputStructured() && request.ApprovalPolicy == db.ApprovalPolicySameHost {
			fmt.Printf("Review policy: %s\n", request.ApprovalPolicy.Label())
		}

		// Step 3: If yield mode and not immediately approved, return request info
		if flagRunYield && request.Status == db.StatusPending {
			resp := map[string]any{
				"status":        "pending",
				"request_id":    request.ID,
				"tier":          string(request.RiskTier),
				"min_approvals": request.MinApprovals,
				"message":       "Request created, yielding to background. Check status with: slb status " + request.ID,
			}
			addApprovalPolicyMetadata(resp, request.ApprovalPolicy)
			addRequestAdmissionMetadata(resp, result)
			return out.Write(resp)
		}

		// Step 4: Advance due policy and wait without requiring a daemon.
		// The client's wait deadline must never overwrite a peer's decision.
		requestID := request.ID
		request, err = core.WaitForDecision(cmd.Context(), dbConn, requestID, core.WaitOptions{
			ConfigPath: flagConfig, Timeout: waitTimeout,
		})
		if err != nil {
			status := "wait_failed"
			if errors.Is(err, context.DeadlineExceeded) {
				status = "timeout"
			} else if errors.Is(err, context.Canceled) {
				status = "cancelled"
			}
			return writeError(cmd, out, status, command,
				fmt.Errorf("client wait ended for request %s: %w", requestID, err))
		}
		if request.Status != db.StatusApproved {
			return writeError(cmd, out, string(request.Status), command,
				fmt.Errorf("request %s is %s, not approved for execution", request.ID, request.Status))
		}

		// Step 5: Execute the approved command
		// Waiting can outlive a notification-policy change. Reload the selected
		// configuration before choosing the execution notification route.
		cfg, err = config.Load(config.LoadOptions{ProjectDir: project, ConfigPath: flagConfig})
		if err != nil {
			return writeError(cmd, out, "config_failed", command, fmt.Errorf("loading execution config: %w", err))
		}
		exitCode, err := runApprovedRequest(cmd.Context(), out, dbConn, cfg, project, request.ID)
		if err != nil {
			cmd.SilenceErrors = true // The execution response already contains it.
			cmd.SilenceUsage = true
			return err
		}
		if exitCode != 0 {
			return commandExitError{code: exitCode}
		}
		return nil
	},
}

// approvalWaitDuration validates before creating requests or attachments.
// Conversion must not overflow and silently turn a bounded wait into infinity.
func approvalWaitDuration(seconds int) (time.Duration, error) {
	if seconds <= 0 || int64(seconds) > int64((1<<63-1)/time.Second) {
		return 0, fmt.Errorf("--timeout must be a positive, representable number of seconds")
	}
	return time.Duration(seconds) * time.Second, nil
}

// runSafeCommandChecked is the no-approval launch boundary. Recheck before
// creating logs or entering the execution-only helper below; an admission-time
// SAFE observation must not outlive the session or policy that produced it.
func runSafeCommandChecked(cmd *cobra.Command, out *output.Writer, database *db.DB, command, cwd, project string) (int, error) {
	spec := core.CommandSpec{Raw: command, Cwd: cwd, Shell: true}
	if err := core.CheckSafeExecution(cmd.Context(), database, spec, project, flagSessionID, flagConfig); err != nil {
		return -1, writeError(cmd, out, "safe_recheck_failed", command, err)
	}
	return runSafeCommand(cmd, out, command, cwd, project)
}

// runSafeCommand handles execution/output only, after runSafeCommandChecked.
func runSafeCommand(cmd *cobra.Command, out *output.Writer, command, cwd, project string) (int, error) {
	logPath, err := createRunLogFile(project, "safe")
	if err != nil {
		return 0, writeError(cmd, out, "log_create_failed", command, err)
	}

	spec := &db.CommandSpec{
		Raw:   command,
		Cwd:   cwd,
		Shell: true,
	}
	spec.Hash = db.ComputeCommandHash(*spec)

	// A typed nil *os.File is a non-nil io.Writer and breaks output copying.
	var streamWriter io.Writer
	if !executionOutputStructured() {
		streamWriter = os.Stdout
	}

	result, execErr := core.RunCommand(cmd.Context(), spec, logPath, streamWriter)

	exitCode := -1
	durationMs := int64(0)
	status := "not_executed"
	capturedOutput := ""
	if result != nil {
		exitCode = result.ExitCode
		durationMs = result.Duration.Milliseconds()
		capturedOutput = result.Output
		status = "execution_failed"
		if execErr == nil && exitCode == 0 {
			status = "executed"
		} else if errors.Is(execErr, context.DeadlineExceeded) {
			status = "timed_out"
		}
	} else if execErr == nil {
		execErr = errors.New("command runner returned no execution outcome")
	}
	if execErr == nil && exitCode != 0 {
		execErr = commandExitError{code: exitCode}
	}

	resp := map[string]any{
		"status":           status,
		"executed":         result != nil,
		"command":          command,
		"exit_code":        exitCode,
		"duration_ms":      durationMs,
		"log_path":         logPath,
		"tier":             "safe",
		"skipped_approval": true,
		"output":           capturedOutput,
	}
	if execErr != nil {
		resp["error"] = execErr.Error()
	}

	if executionOutputStructured() {
		if err := out.Write(resp); err != nil {
			return exitCode, err
		}
		if execErr != nil {
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
		}
		return exitCode, execErr
	}

	if execErr != nil {
		fmt.Fprintf(os.Stderr, "[slb] Execution failed: %s\n", execErr.Error())
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
	}
	return exitCode, execErr
}

func runApprovedRequest(ctx context.Context, out *output.Writer, dbConn *db.DB, cfg config.Config, project, requestID string) (int, error) {
	executor := core.NewExecutor(dbConn, nil).WithNotifier(buildAgentMailNotifier(project, cfg))

	execResult, execErr := executor.ExecuteApprovedRequest(ctx, core.ExecuteOptions{
		RequestID:         requestID,
		SessionID:         flagSessionID,
		LogDir:            filepath.Join(project, ".slb", "logs"),
		SuppressOutput:    executionOutputStructured(),
		CaptureRollback:   cfg.General.EnableRollbackCapture,
		MaxRollbackSizeMB: cfg.General.MaxRollbackSizeMB,
	})

	resp, execErr := executionOutcomeFor(requestID, execResult, execErr)

	if executionOutputStructured() {
		if err := out.Write(resp); err != nil {
			return resp.ExitCode, err
		}
		return resp.ExitCode, execErr
	}
	if resp.ApprovalPolicy != "" {
		fmt.Printf("Approval policy: %s\n", resp.ApprovalPolicyLabel)
	}
	if resp.Assurance != "" {
		fmt.Printf("Evidence assurance: %s\n", resp.Assurance)
	}

	if execErr != nil {
		fmt.Fprintf(os.Stderr, "[slb] Execution failed: %s\n", execErr.Error())
	}
	return resp.ExitCode, execErr
}

func createRunLogFile(project, prefix string) (string, error) {
	if prefix == "" {
		prefix = "run"
	}
	baseDir := ".slb/logs"
	if project != "" {
		baseDir = filepath.Join(project, ".slb", "logs")
	}
	if err := os.MkdirAll(baseDir, 0700); err != nil {
		return "", fmt.Errorf("creating log dir: %w", err)
	}

	timestamp := time.Now().Format("20060102-150405")
	// SAFE runs have no request ID to distinguish concurrent executions.
	// Exclusive randomized creation keeps one run from truncating another's
	// audit trail or following a pre-existing log-file symlink.
	f, err := os.CreateTemp(baseDir, fmt.Sprintf("%s-*_%s.log", timestamp, prefix))
	if err != nil {
		return "", fmt.Errorf("creating log file: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("closing new run log: %w", err)
	}
	return f.Name(), nil
}

// ExecutionDecision represents the result of evaluating whether a request
// should be executed. This is returned by the pure evaluation function for testability.
type ExecutionDecision struct {
	ShouldExecute         bool
	ShouldContinuePolling bool
	Reason                string
}

// evaluateRequestForExecution is a pure function that determines what action to take
// when polling a request for execution. This function should maintain 100% test coverage
// as it contains the core polling decision logic.
//
// Decision rules:
//   - StatusApproved: Execute the command
//   - Terminal status (rejected, timeout, cancelled, execution_failed, timed_out): Stop with error
//   - StatusPending: Continue polling
func evaluateRequestForExecution(status db.RequestStatus) ExecutionDecision {
	if status == db.StatusApproved {
		return ExecutionDecision{
			ShouldExecute: true,
			Reason:        "request approved, ready for execution",
		}
	}

	// Check for terminal states (db.IsTerminal doesn't include StatusTimeout,
	// but for execution polling, timeout is definitely terminal)
	if status.IsTerminal() || status == db.StatusTimeout {
		return ExecutionDecision{
			ShouldExecute:         false,
			ShouldContinuePolling: false,
			Reason:                "request in terminal state: " + string(status),
		}
	}

	// Still pending - continue waiting
	return ExecutionDecision{
		ShouldExecute:         false,
		ShouldContinuePolling: true,
		Reason:                "request still pending, continue polling",
	}
}

// Helpers to adapt config into core types ------------------------------------

func toRateLimitConfig(cfg config.Config) core.RateLimitConfig {
	action := core.RateLimitAction(cfg.RateLimits.RateLimitAction)
	switch action {
	case core.RateLimitActionReject, core.RateLimitActionQueue, core.RateLimitActionWarn:
	default:
		action = core.RateLimitActionReject
	}
	return core.RateLimitConfig{
		MaxPendingPerSession: cfg.RateLimits.MaxPendingPerSession,
		MaxRequestsPerMinute: cfg.RateLimits.MaxRequestsPerMinute,
		Action:               action,
	}
}

func toRequestCreatorConfig(cfg config.Config) *core.RequestCreatorConfig {
	timeout := db.DefaultRequestTimeout
	if seconds := int64(cfg.General.RequestTimeoutSecs); seconds > 0 && seconds <= int64((1<<63-1)/time.Second) {
		timeout = time.Duration(seconds) * time.Second
	}
	return &core.RequestCreatorConfig{
		ApprovalPolicy:             db.ApprovalPolicy(cfg.General.ApprovalPolicy),
		EnableDryRun:               cfg.General.EnableDryRun,
		BlockedAgents:              cfg.Agents.Blocked,
		DynamicQuorumEnabled:       false,
		DynamicQuorumFloor:         1,
		RequestTimeout:             timeout,
		ApprovalTTLMinutes:         cfg.General.ApprovalTTLMins,
		ApprovalTTLCriticalMinutes: cfg.General.ApprovalTTLCriticalMins,
		AgentMailEnabled:           cfg.Integrations.AgentMailEnabled,
		AgentMailThread:            cfg.Integrations.AgentMailThread,
		AgentMailSender:            "",
		RequestJournalEnabled:      cfg.Notifications.Requests.Enabled,
		RollbackCapture:            cfg.General.EnableRollbackCapture,
	}
}

// writeError outputs an error response.
func writeError(cmd *cobra.Command, out *output.Writer, status, command string, err error) error {
	resp := map[string]any{
		"status":  status,
		"command": command,
		"error":   err.Error(),
	}

	if GetOutput() == "json" {
		_ = out.Write(resp)
	} else {
		fmt.Fprintf(os.Stderr, "[slb] Error: %s\n", err.Error())
	}

	// Silence Cobra's default error printing since we handled it
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true

	return err
}
