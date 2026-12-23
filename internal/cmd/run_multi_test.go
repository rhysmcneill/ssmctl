package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/spf13/cobra"

	"github.com/rhysmcneill/ssmctl/internal/app"
	"github.com/rhysmcneill/ssmctl/internal/config"
	"github.com/rhysmcneill/ssmctl/internal/output"
	ssmlib "github.com/rhysmcneill/ssmctl/internal/ssm"
)

// fleetApp builds an App whose list/EC2 clients describe three instances
// (api-1 and api-2 online, api-3 offline) and whose SSM client returns
// per-instance stdout and exit codes.
func fleetApp(t *testing.T, outputFormat string, exitCodes map[string]int32) *app.App {
	t.Helper()
	ssmlib.SetPollInterval(10 * time.Millisecond)
	t.Cleanup(func() { ssmlib.SetPollInterval(2 * time.Second) })

	listClient := singlePageListClient([]types.InstanceInformation{
		{InstanceId: aws.String("i-1"), PlatformType: types.PlatformTypeLinux, PingStatus: types.PingStatusOnline},
		{InstanceId: aws.String("i-2"), PlatformType: types.PlatformTypeLinux, PingStatus: types.PingStatusOnline},
		{InstanceId: aws.String("i-3"), PlatformType: types.PlatformTypeLinux, PingStatus: types.PingStatusConnectionLost},
		{InstanceId: aws.String("i-9"), PlatformType: types.PlatformTypeLinux, PingStatus: types.PingStatusOnline},
	})

	names := map[string]string{"i-1": "api-1", "i-2": "api-2", "i-3": "api-3", "i-9": "db-1"}
	ec2Client := &mockEC2CmdClient{
		fn: func(_ context.Context, _ *awsec2.DescribeInstancesInput, _ ...func(*awsec2.Options)) (*awsec2.DescribeInstancesOutput, error) {
			var instances []ec2types.Instance
			for id, name := range names {
				instances = append(instances, ec2types.Instance{
					InstanceId: aws.String(id),
					Tags:       []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String(name)}},
				})
			}
			return &awsec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: instances}}}, nil
		},
	}

	ssmClient := &mockSSMCmdClient{
		sendCommandFn: func(_ context.Context, in *awsssm.SendCommandInput, _ ...func(*awsssm.Options)) (*awsssm.SendCommandOutput, error) {
			return &awsssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-" + in.InstanceIds[0])}}, nil
		},
		getCommandInvocationFn: func(_ context.Context, in *awsssm.GetCommandInvocationInput, _ ...func(*awsssm.Options)) (*awsssm.GetCommandInvocationOutput, error) {
			id := aws.ToString(in.InstanceId)
			return &awsssm.GetCommandInvocationOutput{
				Status:                types.CommandInvocationStatusSuccess,
				StandardOutputContent: aws.String("hello from " + id + "\nline two\n"),
				ResponseCode:          exitCodes[id],
			}, nil
		},
	}

	return &app.App{
		Config:     &config.Config{Output: outputFormat, Timeout: 30 * time.Second},
		SSMClient:  ssmClient,
		ListClient: listClient,
		EC2Client:  ec2Client,
		Printer:    &output.Printer{Format: outputFormat},
	}
}

func executeRunCmdCapture(a *app.App, args []string) (stdout, stderr string, err error) {
	var outBuf, errBuf bytes.Buffer
	root := &cobra.Command{Use: "ssmctl", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(runCmd())
	root.SetArgs(args)
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	a.Printer.Out = &outBuf
	err = root.ExecuteContext(context.WithValue(context.Background(), app.ContextKey{}, a))
	return outBuf.String(), errBuf.String(), err
}

func TestRunCmd_Filter_PrefixesOutputPerInstance(t *testing.T) {
	a := fleetApp(t, "text", nil)

	stdout, stderr, err := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--", "echo", "hi"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Instances are printed as they finish, so only per-instance blocks are
	// guaranteed to be contiguous, not their relative order.
	blocks := []string{
		"[api-1] hello from i-1\n[api-1] line two\n",
		"[api-2] hello from i-2\n[api-2] line two\n",
	}
	if stdout != blocks[0]+blocks[1] && stdout != blocks[1]+blocks[0] {
		t.Errorf("stdout =\n%s\nwant both instance blocks, each contiguous", stdout)
	}
	if !strings.Contains(stderr, "running on 2 instance(s)...") {
		t.Errorf("stderr = %q, want start notice", stderr)
	}
	if !strings.Contains(stderr, "skipping 1 matching instance(s) that are not online") {
		t.Errorf("stderr = %q, want offline skip notice", stderr)
	}
	if strings.Contains(stdout, "db-1") {
		t.Errorf("stdout contains non-matching instance db-1: %q", stdout)
	}
}

func TestRunCmd_Filter_TruncatedOutputWarnsPerInstance(t *testing.T) {
	ssmlib.SetPollInterval(10 * time.Millisecond)
	t.Cleanup(func() { ssmlib.SetPollInterval(2 * time.Second) })

	longOutput := strings.Repeat("a", 24000)

	listClient := singlePageListClient([]types.InstanceInformation{
		{InstanceId: aws.String("i-1"), PlatformType: types.PlatformTypeLinux, PingStatus: types.PingStatusOnline},
	})
	ec2Client := &mockEC2CmdClient{
		fn: func(_ context.Context, _ *awsec2.DescribeInstancesInput, _ ...func(*awsec2.Options)) (*awsec2.DescribeInstancesOutput, error) {
			instances := []ec2types.Instance{
				{InstanceId: aws.String("i-1"), Tags: []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("api-1")}}},
			}
			return &awsec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: instances}}}, nil
		},
	}
	ssmClient := &mockSSMCmdClient{
		sendCommandFn: func(_ context.Context, in *awsssm.SendCommandInput, _ ...func(*awsssm.Options)) (*awsssm.SendCommandOutput, error) {
			return &awsssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-" + in.InstanceIds[0])}}, nil
		},
		getCommandInvocationFn: func(_ context.Context, _ *awsssm.GetCommandInvocationInput, _ ...func(*awsssm.Options)) (*awsssm.GetCommandInvocationOutput, error) {
			return &awsssm.GetCommandInvocationOutput{
				Status:                types.CommandInvocationStatusSuccess,
				StandardOutputContent: aws.String(longOutput),
				ResponseCode:          0,
			}, nil
		},
	}

	a := &app.App{
		Config:     &config.Config{Output: "text", Timeout: 30 * time.Second},
		SSMClient:  ssmClient,
		ListClient: listClient,
		EC2Client:  ec2Client,
		Printer:    &output.Printer{Format: "text"},
	}

	_, stderr, err := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--", "seq", "1", "20000"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(stderr, "[api-1]") || !strings.Contains(stderr, "truncated") {
		t.Errorf("stderr = %q, want a per-instance truncation warning", stderr)
	}

	a2 := &app.App{
		Config:     &config.Config{Output: "json", Timeout: 30 * time.Second},
		SSMClient:  ssmClient,
		ListClient: listClient,
		EC2Client:  ec2Client,
		Printer:    &output.Printer{Format: "json"},
	}
	stdout, _, err := executeRunCmdCapture(a2, []string{"run", "--filter", "api", "--", "seq", "1", "20000"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var got []multiRunOutput
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("output is not a JSON array: %v\nraw: %s", err, stdout)
	}
	if len(got) != 1 || !got[0].Truncated {
		t.Errorf("got = %+v, want one truncated result", got)
	}
}

func TestRunCmd_Filter_AnyFailureReturnsExitCodeError(t *testing.T) {
	a := fleetApp(t, "text", map[string]int32{"i-2": 3})

	_, stderr, err := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--", "false"})

	var exitErr *ExitCodeError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *ExitCodeError, got %v (%T)", err, err)
	}
	if exitErr.ExitCode != 1 {
		t.Errorf("ExitCode = %d, want 1", exitErr.ExitCode)
	}
	if exitErr.Error() != "command failed on 1 of 2 instances" {
		t.Errorf("Error() = %q", exitErr.Error())
	}
	if !strings.Contains(stderr, "[api-2] command exited with code 3") {
		t.Errorf("stderr = %q, want per-instance exit code line", stderr)
	}
}

func TestRunCmd_Platform_JSONOutputIsArray(t *testing.T) {
	a := fleetApp(t, "json", map[string]int32{"i-9": 2})

	stdout, stderr, err := executeRunCmdCapture(a, []string{"run", "--platform", "linux", "--", "uptime"})

	if strings.Contains(stderr, "running on") {
		t.Errorf("stderr = %q, JSON mode should not print progress notices", stderr)
	}

	var exitErr *ExitCodeError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *ExitCodeError, got %v (%T)", err, err)
	}

	var got []multiRunOutput
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("output is not a JSON array: %v\nraw: %s", err, stdout)
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3 online linux instances", len(got))
	}
	byID := map[string]multiRunOutput{}
	for _, r := range got {
		byID[r.InstanceID] = r
	}
	if r := byID["i-9"]; r.Name != "db-1" || r.ExitCode != 2 || r.Stdout != "hello from i-9\nline two\n" {
		t.Errorf("i-9 result = %+v", r)
	}

	var raw []map[string]any
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"instance_id", "name", "stdout", "stderr", "exitCode"} {
		if _, ok := raw[0][key]; !ok {
			t.Errorf("JSON object missing key %q: %v", key, raw[0])
		}
	}
}

func TestRunCmd_Filter_ValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"target with filter", []string{"run", "web-1", "--filter", "api", "--", "uptime"}, "cannot be combined"},
		{"missing target", []string{"run", "--", "uptime"}, "missing <target>"},
		{"empty filter", []string{"run", "--filter", "", "--", "uptime"}, "--filter must not be empty"},
		{"negative concurrency", []string{"run", "--filter", "api", "--concurrency", "-1", "--", "uptime"}, "--concurrency"},
		{"target with tag", []string{"run", "web-1", "--tag", "env=prod", "--", "uptime"}, "cannot be combined"},
		{"invalid tag", []string{"run", "--tag", "=prod", "--", "uptime"}, "invalid --tag"},
		{"tag matches no instance", []string{"run", "--tag", "env=nope", "--", "uptime"}, "no EC2 instances found with tag env=nope"},
		{"no matches", []string{"run", "--filter", "nothing-matches", "--", "uptime"}, "no online instances matched"},
		{"only offline matches", []string{"run", "--filter", "api-3", "--", "uptime"}, "no online instances matched"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := fleetApp(t, "text", nil)
			_, _, err := executeRunCmdCapture(a, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

// failSendFor replaces the app's SSM client with one whose SendCommand fails
// for the given instance and succeeds for all others.
func failSendFor(a *app.App, failID string) {
	a.SSMClient = &mockSSMCmdClient{
		sendCommandFn: func(_ context.Context, in *awsssm.SendCommandInput, _ ...func(*awsssm.Options)) (*awsssm.SendCommandOutput, error) {
			if in.InstanceIds[0] == failID {
				return nil, errors.New("InvalidInstanceId")
			}
			return &awsssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-" + in.InstanceIds[0])}}, nil
		},
		getCommandInvocationFn: func(_ context.Context, _ *awsssm.GetCommandInvocationInput, _ ...func(*awsssm.Options)) (*awsssm.GetCommandInvocationOutput, error) {
			return &awsssm.GetCommandInvocationOutput{
				Status:                types.CommandInvocationStatusSuccess,
				StandardOutputContent: aws.String("ok\n"),
			}, nil
		},
	}
}

func TestRunCmd_Filter_ListErrorIsWrapped(t *testing.T) {
	a := fleetApp(t, "text", nil)
	a.ListClient = &mockListCmdClient{
		fn: func(_ context.Context, _ *awsssm.DescribeInstanceInformationInput, _ ...func(*awsssm.Options)) (*awsssm.DescribeInstanceInformationOutput, error) {
			return nil, errors.New("access denied")
		},
	}

	_, _, err := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--", "uptime"})
	if err == nil || !strings.Contains(err.Error(), "list instances") {
		t.Fatalf("err = %v, want wrapped list instances error", err)
	}
}

func TestRunCmd_Filter_SSMErrorIsReportedPerInstance(t *testing.T) {
	a := fleetApp(t, "text", nil)
	failSendFor(a, "i-2")

	stdout, stderr, err := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--", "uptime"})

	var exitErr *ExitCodeError
	if !errors.As(err, &exitErr) || exitErr.Error() != "command failed on 1 of 2 instances" {
		t.Fatalf("err = %v, want failure on 1 of 2 instances", err)
	}
	if !strings.Contains(stderr, "[api-2] error: ") || !strings.Contains(stderr, "InvalidInstanceId") {
		t.Errorf("stderr = %q, want per-instance SSM error", stderr)
	}
	if stdout != "[api-1] ok\n" {
		t.Errorf("stdout = %q, want only the successful instance", stdout)
	}
}

func TestRunCmd_Filter_JSONIncludesPerInstanceError(t *testing.T) {
	a := fleetApp(t, "json", nil)
	failSendFor(a, "i-2")

	stdout, _, _ := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--", "uptime"})

	var got []multiRunOutput
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("output is not a JSON array: %v\nraw: %s", err, stdout)
	}
	for _, r := range got {
		switch r.InstanceID {
		case "i-1":
			if r.Error != "" || r.Stdout != "ok\n" {
				t.Errorf("i-1 = %+v, want success", r)
			}
		case "i-2":
			if !strings.Contains(r.Error, "InvalidInstanceId") {
				t.Errorf("i-2 error = %q, want SSM error", r.Error)
			}
		}
	}
}

func TestRunCmd_Platform_WindowsUsesPowerShell(t *testing.T) {
	a := fleetApp(t, "text", nil)
	a.ListClient = singlePageListClient([]types.InstanceInformation{
		{InstanceId: aws.String("i-win"), PlatformType: types.PlatformTypeWindows, PingStatus: types.PingStatusOnline},
	})

	var gotDocument string
	var gotCommands []string
	a.SSMClient = &mockSSMCmdClient{
		sendCommandFn: func(_ context.Context, in *awsssm.SendCommandInput, _ ...func(*awsssm.Options)) (*awsssm.SendCommandOutput, error) {
			gotDocument = aws.ToString(in.DocumentName)
			gotCommands = append([]string(nil), in.Parameters["commands"]...)
			return &awsssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-win")}}, nil
		},
		getCommandInvocationFn: func(_ context.Context, _ *awsssm.GetCommandInvocationInput, _ ...func(*awsssm.Options)) (*awsssm.GetCommandInvocationOutput, error) {
			return &awsssm.GetCommandInvocationOutput{Status: types.CommandInvocationStatusSuccess}, nil
		},
	}

	if _, _, err := executeRunCmdCapture(a, []string{"run", "--platform", "windows", "--", "Write-Output", "it's"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotDocument != "AWS-RunPowerShellScript" {
		t.Errorf("DocumentName = %q, want AWS-RunPowerShellScript", gotDocument)
	}
	if want := []string{`Write-Output 'it''s'`}; len(gotCommands) != 1 || gotCommands[0] != want[0] {
		t.Errorf("commands = %#v, want %#v", gotCommands, want)
	}
}

func TestRunCmd_Filter_StdoutWriteErrorIsReturned(t *testing.T) {
	a := fleetApp(t, "text", nil)

	root := &cobra.Command{Use: "ssmctl", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(runCmd())
	root.SetArgs([]string{"run", "--filter", "api", "--", "uptime"})
	root.SetOut(errWriter{})
	root.SetErr(&bytes.Buffer{})
	err := root.ExecuteContext(context.WithValue(context.Background(), app.ContextKey{}, a))

	if err == nil || !strings.Contains(err.Error(), "write stdout") {
		t.Fatalf("err = %v, want write stdout error", err)
	}
}

func TestRunCmd_Filter_JSONPrintErrorIsReturned(t *testing.T) {
	a := fleetApp(t, "json", nil)

	root := &cobra.Command{Use: "ssmctl", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(runCmd())
	root.SetArgs([]string{"run", "--filter", "api", "--", "uptime"})
	root.SetErr(&bytes.Buffer{})
	a.Printer.Out = errWriter{}
	err := root.ExecuteContext(context.WithValue(context.Background(), app.ContextKey{}, a))

	if err == nil || !strings.Contains(err.Error(), "write output") {
		t.Fatalf("err = %v, want write output error", err)
	}
}

func TestRunCmd_SingleTarget_WriteErrorsAreReturned(t *testing.T) {
	tests := []struct {
		name       string
		output     string
		failStdout bool
		failStderr bool
		wantErr    string
	}{
		{"json print fails", "json", false, false, "write output"},
		{"stdout fails", "text", true, false, "write stdout"},
		{"stderr fails", "text", false, true, "write stderr"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ssmlib.SetPollInterval(10 * time.Millisecond)
			t.Cleanup(func() { ssmlib.SetPollInterval(2 * time.Second) })

			a := &app.App{
				Config: &config.Config{Output: tc.output, Timeout: 30 * time.Second},
				SSMClient: &mockSSMCmdClient{
					sendCommandFn: func(_ context.Context, _ *awsssm.SendCommandInput, _ ...func(*awsssm.Options)) (*awsssm.SendCommandOutput, error) {
						return &awsssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-1")}}, nil
					},
					getCommandInvocationFn: func(_ context.Context, _ *awsssm.GetCommandInvocationInput, _ ...func(*awsssm.Options)) (*awsssm.GetCommandInvocationOutput, error) {
						return &awsssm.GetCommandInvocationOutput{
							Status:                types.CommandInvocationStatusSuccess,
							StandardOutputContent: aws.String("out\n"),
							StandardErrorContent:  aws.String("warn\n"),
						}, nil
					},
				},
				Printer: &output.Printer{Format: tc.output},
			}

			var stdout, stderr io.Writer = &bytes.Buffer{}, &bytes.Buffer{}
			if tc.failStdout {
				stdout = errWriter{}
			}
			if tc.failStderr {
				stderr = errWriter{}
			}
			a.Printer.Out = stdout
			if tc.output == "json" {
				a.Printer.Out = errWriter{}
			}

			root := &cobra.Command{Use: "ssmctl", SilenceErrors: true, SilenceUsage: true}
			root.AddCommand(runCmd())
			root.SetArgs([]string{"run", "i-123", "--", "echo", "hi"})
			root.SetOut(stdout)
			root.SetErr(stderr)
			err := root.ExecuteContext(context.WithValue(context.Background(), app.ContextKey{}, a))

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestPrintPrefixedResult_WriteErrors(t *testing.T) {
	inst := ssmlib.InstanceInfo{InstanceID: "i-1", Name: "api-1"}
	tests := []struct {
		name       string
		result     ssmlib.TargetResult
		failStdout bool
		wantErr    string
	}{
		{
			name:    "error result, stderr fails",
			result:  ssmlib.TargetResult{Instance: inst, Err: errors.New("boom")},
			wantErr: "write stderr",
		},
		{
			name:       "stdout fails",
			result:     ssmlib.TargetResult{Instance: inst, Result: &ssmlib.Result{Stdout: "out\n"}},
			failStdout: true,
			wantErr:    "write stdout",
		},
		{
			name:    "stderr fails",
			result:  ssmlib.TargetResult{Instance: inst, Result: &ssmlib.Result{Stderr: "warn\n", ExitCode: 1}},
			wantErr: "write stderr",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr io.Writer = &bytes.Buffer{}, errWriter{}
			if tc.failStdout {
				stdout, stderr = errWriter{}, &bytes.Buffer{}
			}
			err := printPrefixedResult(stdout, stderr, tc.result)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestPrefixLines(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"trailing newline", "a\nb\n", "[x] a\n[x] b\n"},
		{"no trailing newline", "a\nb", "[x] a\n[x] b\n"},
		{"blank line kept", "a\n\nb\n", "[x] a\n[x] \n[x] b\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := prefixLines("x", tc.in); got != tc.want {
				t.Errorf("prefixLines(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// withTags gives every fleet instance an env tag (api-* = prod, db-1 = staging).
func withTags(a *app.App) {
	envs := map[string]string{"i-1": "prod", "i-2": "prod", "i-3": "prod", "i-9": "staging"}
	a.EC2Client = &mockEC2CmdClient{
		fn: func(_ context.Context, _ *awsec2.DescribeInstancesInput, _ ...func(*awsec2.Options)) (*awsec2.DescribeInstancesOutput, error) {
			var instances []ec2types.Instance
			for id, env := range envs {
				instances = append(instances, ec2types.Instance{
					InstanceId: aws.String(id),
					Tags:       []ec2types.Tag{{Key: aws.String("env"), Value: aws.String(env)}},
				})
			}
			return &awsec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: instances}}}, nil
		},
	}
}

func TestRunCmd_Tag_SelectsMatchingOnlineInstances(t *testing.T) {
	a := fleetApp(t, "text", nil)
	withTags(a)

	stdout, stderr, err := executeRunCmdCapture(a, []string{"run", "--tag", "env=prod", "--", "echo", "hi"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{"hello from i-1", "hello from i-2"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout = %q, want %q", stdout, want)
		}
	}
	if strings.Contains(stdout, "i-9") {
		t.Errorf("stdout includes non-matching instance: %q", stdout)
	}
	if !strings.Contains(stderr, "running on 2 instance(s)...") {
		t.Errorf("stderr = %q, want start notice", stderr)
	}
}

// hangingSSM makes every command stay InProgress so only the client-side
// --timeout can end the wait.
func hangingSSM(a *app.App) {
	a.SSMClient = &mockSSMCmdClient{
		sendCommandFn: func(_ context.Context, in *awsssm.SendCommandInput, _ ...func(*awsssm.Options)) (*awsssm.SendCommandOutput, error) {
			return &awsssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-" + in.InstanceIds[0])}}, nil
		},
		getCommandInvocationFn: func(_ context.Context, _ *awsssm.GetCommandInvocationInput, _ ...func(*awsssm.Options)) (*awsssm.GetCommandInvocationOutput, error) {
			return &awsssm.GetCommandInvocationOutput{Status: types.CommandInvocationStatusInProgress}, nil
		},
	}
}

func TestRunCmd_Timeout_SingleTarget(t *testing.T) {
	a := fleetApp(t, "text", nil)
	hangingSSM(a)
	a.Config.Timeout = 50 * time.Millisecond

	_, _, err := executeRunCmdCapture(a, []string{"run", "i-1", "--", "sleep", "120"})
	var te *ssmlib.TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want *ssm.TimeoutError", err)
	}
	var ee *ExitCodeError
	if errors.As(err, &ee) {
		t.Errorf("timeout must not be an ExitCodeError (exit code would be forwarded)")
	}
}

// panicOnSendSSM returns an SSM client that fails the test if SendCommand is
// ever invoked — used to assert --dry-run never executes anything.
func panicOnSendSSM(t *testing.T) ssmlib.ClientAPI {
	t.Helper()
	return &mockSSMCmdClient{
		sendCommandFn: func(context.Context, *awsssm.SendCommandInput, ...func(*awsssm.Options)) (*awsssm.SendCommandOutput, error) {
			t.Fatal("SendCommand should not be called in --dry-run mode")
			return nil, nil
		},
	}
}

func TestRunCmd_DryRun_TextOutput_DoesNotExecute(t *testing.T) {
	a := fleetApp(t, "text", nil)
	a.SSMClient = panicOnSendSSM(t)

	stdout, _, err := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--dry-run", "--", "rm", "-rf", "/"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(stdout, `Dry run: would run "rm -rf /" on 2 instance(s):`) {
		t.Errorf("stdout = %q, want dry-run summary", stdout)
	}
	if !strings.Contains(stdout, "api-1") || !strings.Contains(stdout, "api-2") {
		t.Errorf("stdout = %q, want matched instances listed", stdout)
	}
	if strings.Contains(stdout, "db-1") {
		t.Errorf("stdout = %q, must not include non-matching instance", stdout)
	}
}

func TestRunCmd_DryRun_JSONOutput_DoesNotExecute(t *testing.T) {
	a := fleetApp(t, "json", nil)
	a.SSMClient = panicOnSendSSM(t)

	stdout, _, err := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--dry-run", "--", "uptime"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var got dryRunOutput
	if jerr := json.Unmarshal([]byte(stdout), &got); jerr != nil {
		t.Fatalf("output is not valid JSON: %v\nraw: %s", jerr, stdout)
	}
	if !got.DryRun {
		t.Error("expected dryRun=true")
	}
	if got.Command != "uptime" {
		t.Errorf("command = %q, want %q", got.Command, "uptime")
	}
	if len(got.Instances) != 2 {
		t.Fatalf("got %d instances, want 2", len(got.Instances))
	}
}

func TestRunCmd_DryRun_RequiresFleetTargeting(t *testing.T) {
	a := fleetApp(t, "text", nil)
	a.SSMClient = panicOnSendSSM(t)

	_, _, err := executeRunCmdCapture(a, []string{"run", "i-1", "--dry-run", "--", "uptime"})
	if err == nil || !strings.Contains(err.Error(), "--dry-run requires --filter, --platform, or --tag") {
		t.Fatalf("err = %v, want --dry-run requires ... error", err)
	}
}

// writeOnce succeeds for its first Write call and fails every call after —
// used to reach a later write-failure branch that an always-failing writer
// would short-circuit past.
type writeOnce struct{ n int }

func (w *writeOnce) Write(p []byte) (int, error) {
	w.n++
	if w.n == 1 {
		return len(p), nil
	}
	return 0, errors.New("write error")
}

func TestPrintDryRun_TableWriteErrorIsReturned(t *testing.T) {
	cmd := &cobra.Command{Use: "test"}
	out := &writeOnce{}
	cmd.SetOut(out)

	a := &app.App{Printer: &output.Printer{Format: "text"}}
	instances := []ssmlib.InstanceInfo{{InstanceID: "i-1", Name: "api-1"}}

	err := printDryRun(cmd, a, instances, "uptime", false)
	if err == nil {
		t.Fatal("expected error when the instance table fails to write, got nil")
	}
}

func TestRunCmd_DryRun_TextWriteErrorIsReturned(t *testing.T) {
	a := fleetApp(t, "text", nil)
	a.SSMClient = panicOnSendSSM(t)

	root := &cobra.Command{Use: "ssmctl", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(runCmd())
	root.SetArgs([]string{"run", "--filter", "api", "--dry-run", "--", "uptime"})
	root.SetOut(errWriter{})
	root.SetErr(&bytes.Buffer{})
	err := root.ExecuteContext(context.WithValue(context.Background(), app.ContextKey{}, a))

	if err == nil || !strings.Contains(err.Error(), "write output") {
		t.Fatalf("err = %v, want write output error", err)
	}
}

func TestRunCmd_DryRun_JSONWriteErrorIsReturned(t *testing.T) {
	a := fleetApp(t, "json", nil)
	a.SSMClient = panicOnSendSSM(t)
	a.Printer.Out = errWriter{}

	root := &cobra.Command{Use: "ssmctl", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(runCmd())
	root.SetArgs([]string{"run", "--filter", "api", "--dry-run", "--", "uptime"})
	root.SetErr(&bytes.Buffer{})
	err := root.ExecuteContext(context.WithValue(context.Background(), app.ContextKey{}, a))

	if err == nil || !strings.Contains(err.Error(), "write output") {
		t.Fatalf("err = %v, want write output error", err)
	}
}

func TestRunCmd_Timeout_MultiInstanceJSONError(t *testing.T) {
	a := fleetApp(t, "json", nil)
	hangingSSM(a)
	a.Config.Timeout = 50 * time.Millisecond

	stdout, _, err := executeRunCmdCapture(a, []string{"run", "--filter", "api", "--", "sleep", "120"})
	if err == nil {
		t.Fatalf("expected error when instances time out")
	}
	var got []multiRunOutput
	if jerr := json.Unmarshal([]byte(stdout), &got); jerr != nil {
		t.Fatalf("invalid JSON %q: %v", stdout, jerr)
	}
	if len(got) != 2 {
		t.Fatalf("got %d results, want 2: %v", len(got), got)
	}
	for _, r := range got {
		if !strings.Contains(r.Error, "timed out after 50ms") {
			t.Errorf("%s error = %q, want timeout message", r.InstanceID, r.Error)
		}
	}
}
