package ssm

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

func TestStartSession_EmptyRegion(t *testing.T) {
	err := StartSession(context.Background(), &ssm.Client{}, "i-1234567890abcdef0", "", "", "")
	if err == nil {
		t.Fatal("expected error for empty region, got nil")
	}
}

func TestStartSession_DocumentName(t *testing.T) {
	tests := []struct {
		name         string
		documentName string
		want         *string
	}{
		{name: "omitted uses account default", documentName: "", want: nil},
		{name: "custom document", documentName: "MySessionDocument", want: aws.String("MySessionDocument")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withNoopPluginRunner(t)
			client := &capturedStartSession{}

			if err := StartSession(context.Background(), client, "i-abc", tt.documentName, "us-east-1", ""); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if client.input == nil {
				t.Fatal("StartSession was not called")
			}
			if got := aws.ToString(client.input.Target); got != "i-abc" {
				t.Errorf("Target = %q, want %q", got, "i-abc")
			}
			got := client.input.DocumentName
			if (got == nil) != (tt.want == nil) || aws.ToString(got) != aws.ToString(tt.want) {
				t.Errorf("DocumentName = %v, want %v", got, tt.want)
			}
		})
	}
}
