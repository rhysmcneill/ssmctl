package cmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// errWriter is defined in param_test.go and reused here.

type errReader struct{}

func (errReader) Read(_ []byte) (int, error) { return 0, errors.New("read error") }

func newConfirmTestCmd(stdin string) (*cobra.Command, *strings.Builder) {
	cmd := &cobra.Command{Use: "test"}
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	return cmd, &out
}

func TestConfirmAction_Yes(t *testing.T) {
	cmd, _ := newConfirmTestCmd("y\n")
	ok, err := confirmAction(cmd, "proceed?")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Error("expected confirmed=true for 'y'")
	}
}

func TestConfirmAction_YesLong(t *testing.T) {
	cmd, _ := newConfirmTestCmd("yes\n")
	ok, err := confirmAction(cmd, "proceed?")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Error("expected confirmed=true for 'yes'")
	}
}

func TestConfirmAction_No(t *testing.T) {
	cmd, _ := newConfirmTestCmd("n\n")
	ok, err := confirmAction(cmd, "proceed?")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Error("expected confirmed=false for 'n'")
	}
}

func TestConfirmAction_EmptyInput_DeclinesByDefault(t *testing.T) {
	cmd, _ := newConfirmTestCmd("\n")
	ok, err := confirmAction(cmd, "proceed?")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Error("expected confirmed=false for empty input")
	}
}

func TestConfirmAction_EOF_DeclinesByDefault(t *testing.T) {
	cmd, _ := newConfirmTestCmd("")
	ok, err := confirmAction(cmd, "proceed?")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Error("expected confirmed=false on EOF")
	}
}

func TestConfirmAction_WritePromptError(t *testing.T) {
	cmd := &cobra.Command{Use: "test"}
	cmd.SetErr(errWriter{})
	cmd.SetIn(strings.NewReader("y\n"))

	if _, err := confirmAction(cmd, "proceed?"); err == nil {
		t.Fatal("expected error when writing the prompt fails, got nil")
	}
}

func TestConfirmAction_ReadError(t *testing.T) {
	cmd, _ := newConfirmTestCmd("")
	cmd.SetIn(errReader{})

	if _, err := confirmAction(cmd, "proceed?"); err == nil {
		t.Fatal("expected error when reading confirmation fails, got nil")
	}
}

func TestConfirmAction_WritesPromptToStderr(t *testing.T) {
	cmd, out := newConfirmTestCmd("y\n")
	if _, err := confirmAction(cmd, "delete it?"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "delete it? [y/N]: ") {
		t.Errorf("expected prompt text in output, got: %s", out.String())
	}
}
