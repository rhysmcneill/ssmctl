// Package ssm provides utilities for interacting with AWS Systems Manager,
// including session management, remote command execution, and file transfers
// to EC2 instances.
package ssm

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// RunAPI is the subset of ssm.Client used by RunCommand.
// *ssm.Client satisfies this interface automatically.
type RunAPI interface {
	SendCommand(ctx context.Context, in *ssm.SendCommandInput, opts ...func(*ssm.Options)) (*ssm.SendCommandOutput, error)
	GetCommandInvocation(ctx context.Context, in *ssm.GetCommandInvocationInput, opts ...func(*ssm.Options)) (*ssm.GetCommandInvocationOutput, error)
}

// pollInterval controls how often GetCommandInvocation is called.
// Overridden in tests to avoid slow ticker waits.
var pollInterval = 2 * time.Second

// SetPollInterval overrides the polling interval used by RunCommand.
// Intended for use in tests to avoid slow ticker waits.
func SetPollInterval(d time.Duration) {
	pollInterval = d
}

// Result contains the output and exit code from a remote command execution.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
	// Truncated reports whether Stdout or Stderr hit SSM's inline content
	// limit and may be missing data beyond maxInlineOutputChars.
	Truncated bool
}

// maxInlineOutputChars is the number of characters SSM returns per stream
// (StandardOutputContent/StandardErrorContent) in GetCommandInvocation before
// truncating. Output at or beyond this length should be treated as cut off.
const maxInlineOutputChars = 24000

// Statuses SSM can report that the SDK enum does not define.
const (
	statusUndeliverable types.CommandInvocationStatus = "Undeliverable"
	statusTerminated    types.CommandInvocationStatus = "Terminated"
)

// StatusError is returned when an SSM command ends in a terminal status that
// does not correspond to a script exit code (for example TimedOut or
// Undeliverable), where SSM reports a meaningless ResponseCode of -1.
type StatusError struct {
	InstanceID string
	Status     types.CommandInvocationStatus
	Details    string
	Stdout     string
	Stderr     string
}

func (e *StatusError) Error() string {
	info := fmt.Sprintf("status: %s", e.Status)
	if e.Details != "" {
		info += fmt.Sprintf(", details: %s", e.Details)
	}
	switch e.Status {
	case types.CommandInvocationStatusTimedOut:
		return fmt.Sprintf("command timed out on %s (%s)", e.InstanceID, info)
	case types.CommandInvocationStatusCancelled, types.CommandInvocationStatusCancelling:
		return fmt.Sprintf("command was cancelled on %s (%s)", e.InstanceID, info)
	case statusUndeliverable:
		return fmt.Sprintf("command was not delivered to %s (%s) — is the SSM agent running?", e.InstanceID, info)
	case statusTerminated:
		return fmt.Sprintf("command was terminated on %s (%s)", e.InstanceID, info)
	default:
		return fmt.Sprintf("command did not complete on %s (%s)", e.InstanceID, info)
	}
}

// TimeoutError is returned when the client-side --timeout elapses before the
// command reaches a terminal status.
type TimeoutError struct {
	InstanceID string
	Timeout    time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("command timed out after %s on %s", e.Timeout, e.InstanceID)
}

// CancelAPI is implemented by *ssm.Client. When the RunAPI also satisfies it,
// a timed-out command is cancelled on a best-effort basis.
type CancelAPI interface {
	CancelCommand(ctx context.Context, in *ssm.CancelCommandInput, opts ...func(*ssm.Options)) (*ssm.CancelCommandOutput, error)
}

// minDeliveryTimeoutSeconds is SSM's minimum SendCommand TimeoutSeconds. It
// only bounds how long SSM waits for the agent to start the command; the
// user's timeout bounds execution via executionTimeout and the poll deadline.
const minDeliveryTimeoutSeconds = 30

// cancelGrace bounds the best-effort CancelCommand call after a timeout.
const cancelGrace = 5 * time.Second

// isStatusFailure reports whether a terminal invocation status means the
// script never produced a real exit code.
func isStatusFailure(status types.CommandInvocationStatus, responseCode int32) bool {
	switch status {
	case types.CommandInvocationStatusSuccess:
		return false
	case types.CommandInvocationStatusFailed:
		return responseCode == -1
	default:
		return true
	}
}

const (
	runShellDocument      = "AWS-RunShellScript"
	runPowerShellDocument = "AWS-RunPowerShellScript"
)

// RunCommand sends a command to an EC2 instance via Systems Manager and waits
// for completion. It polls for the command invocation status until the command
// finishes or the context is cancelled. Returns the command output and exit code.
func RunCommand(ctx context.Context, client RunAPI, instanceID string, command []string, timeout time.Duration) (*Result, error) {
	return runCommandWithDocument(ctx, client, instanceID, runShellDocument, command, timeout)
}

// RunPowerShellCommand sends a command to a Windows EC2 instance via Systems
// Manager using the AWS-RunPowerShellScript document.
func RunPowerShellCommand(ctx context.Context, client RunAPI, instanceID string, command []string, timeout time.Duration) (*Result, error) {
	return runCommandWithDocument(ctx, client, instanceID, runPowerShellDocument, command, timeout)
}

// RunCommandForTarget chooses the appropriate SSM Run Command document for the
// resolved target platform.
func RunCommandForTarget(ctx context.Context, client RunAPI, target TargetInfo, command []string, timeout time.Duration) (*Result, error) {
	if target.IsWindows() {
		return RunPowerShellCommand(ctx, client, target.InstanceID, command, timeout)
	}
	return RunCommand(ctx, client, target.InstanceID, command, timeout)
}

func runCommandWithDocument(ctx context.Context, client RunAPI, instanceID, documentName string, command []string, timeout time.Duration) (*Result, error) {
	// executionTimeout is a whole number of seconds (min 1); round up so the
	// agent never stops the command before the client gives up.
	executionTimeout := max(int64(1), int64((timeout+time.Second-1)/time.Second))

	resp, err := client.SendCommand(ctx, &ssm.SendCommandInput{
		InstanceIds:  []string{instanceID},
		DocumentName: aws.String(documentName),
		Parameters: map[string][]string{
			"commands":         command,
			"executionTimeout": {strconv.FormatInt(executionTimeout, 10)},
		},
		TimeoutSeconds: aws.Int32(minDeliveryTimeoutSeconds),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to send command: %w", err)
	}

	commandID := aws.ToString(resp.Command.CommandId)

	pollCtx, stop := context.WithTimeout(ctx, timeout)
	defer stop()

	// timedOut reports whether the poll deadline (not the caller's context)
	// ended the wait, and if so cancels the remote command.
	timedOut := func() error {
		if ctx.Err() != nil || !errors.Is(pollCtx.Err(), context.DeadlineExceeded) {
			return nil
		}
		cancelCommand(ctx, client, commandID, instanceID)
		return &TimeoutError{InstanceID: instanceID, Timeout: timeout}
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-pollCtx.Done():
			if err := timedOut(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("context cancelled: %w", ctx.Err())
		case <-ticker.C:
			inv, err := client.GetCommandInvocation(pollCtx, &ssm.GetCommandInvocationInput{
				CommandId:  aws.String(commandID),
				InstanceId: aws.String(instanceID),
			})
			if err != nil {
				// SSM may not have recorded the invocation yet — retry
				var notFound *types.InvocationDoesNotExist
				if errors.As(err, &notFound) {
					continue
				}
				if terr := timedOut(); terr != nil {
					return nil, terr
				}
				return nil, fmt.Errorf("failed to get command invocation: %w", err)
			}

			switch inv.Status {
			case types.CommandInvocationStatusPending,
				types.CommandInvocationStatusInProgress,
				types.CommandInvocationStatusDelayed:
				continue
			default:
				res := &Result{
					Stdout:   aws.ToString(inv.StandardOutputContent),
					Stderr:   aws.ToString(inv.StandardErrorContent),
					ExitCode: int(inv.ResponseCode),
				}
				res.Truncated = len(res.Stdout) >= maxInlineOutputChars || len(res.Stderr) >= maxInlineOutputChars
				if isStatusFailure(inv.Status, inv.ResponseCode) {
					return nil, &StatusError{
						InstanceID: instanceID,
						Status:     inv.Status,
						Details:    aws.ToString(inv.StatusDetails),
						Stdout:     res.Stdout,
						Stderr:     res.Stderr,
					}
				}
				return res, nil
			}
		}
	}
}

// cancelCommand asks SSM to cancel a command that outlived the client-side
// timeout. It is best-effort: failures are ignored because the timeout error
// is what the user needs to see, and executionTimeout stops the process anyway.
func cancelCommand(ctx context.Context, client RunAPI, commandID, instanceID string) {
	c, ok := client.(CancelAPI)
	if !ok {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelGrace)
	defer cancel()
	_, _ = c.CancelCommand(cctx, &ssm.CancelCommandInput{
		CommandId:   aws.String(commandID),
		InstanceIds: []string{instanceID},
	})
}
