package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rhysmcneill/ssmctl/internal/app"
	ssmlib "github.com/rhysmcneill/ssmctl/internal/ssm"
)

// approxInBandUploadLimit is the practical size limit for in-band (non-S3)
// uploads documented in cp's help text; --dry-run warns above it.
const approxInBandUploadLimit = 2 * 1024 * 1024

type cpOptions struct {
	via         string
	keepStaging bool
	dryRun      bool
}

// cpDryRunOutput is printed by --dry-run instead of performing the transfer.
type cpDryRunOutput struct {
	DryRun      bool   `json:"dryRun"`
	Direction   string `json:"direction"`
	InstanceID  string `json:"instance_id"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Via         string `json:"via"`
	StagingURL  string `json:"staging_url,omitempty"`
	LocalBytes  int64  `json:"local_bytes,omitempty"`
	Warning     string `json:"warning,omitempty"`
}

func cpCmd() *cobra.Command {
	opts := &cpOptions{}

	cmd := &cobra.Command{
		Use:   "cp <src> <dst>",
		Short: "Copy files to or from a target instance via SSM",
		Long: `Copy files to or from a target instance via SSM.

Remote paths are specified as <instance>:/path/to/file where <instance>
is either an instance ID (i-...) or a Name tag.

Upload:   ssmctl cp ./file.txt my-server:/tmp/file.txt
Download: ssmctl cp my-server:/var/log/app.log ./app.log

Note: in-band SSM transfers are limited to ~2MB uploads and ~36KB downloads.
Use --via s3://bucket/prefix to stage the file in S3 and lift those limits.
Text output shows transfer progress on interactive terminals; JSON and piped
output stay quiet.

Linux/macOS targets use POSIX shell utilities under the hood. Windows targets
use PowerShell for in-band transfers and require the AWS CLI on the instance
for the S3-backed path.

Use --dry-run to resolve the target instance and preview the transfer
(direction, method, and local file size) without copying anything:

  ssmctl cp ./build.tar.gz my-server:/tmp/build.tar.gz --dry-run`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := cmd.Context().Value(app.ContextKey{}).(*app.App)

			srcInstance, srcPath, srcRemote := ssmlib.ParseArg(args[0])
			dstInstance, dstPath, dstRemote := ssmlib.ParseArg(args[1])

			var staging ssmlib.S3Location
			useS3 := strings.TrimSpace(opts.via) != ""
			if useS3 {
				parsed, err := ssmlib.ParseS3URL(opts.via)
				if err != nil {
					return fmt.Errorf("--via: %w", err)
				}
				staging = parsed
			} else if opts.keepStaging {
				return fmt.Errorf("--keep-staging requires --via s3://bucket/prefix")
			}

			var (
				result       *ssmlib.TransferResult
				err          error
				transferOpts = ssmlib.TransferOptions{}
			)
			switch {
			case srcRemote && !dstRemote:
				target, resolveErr := ssmlib.ResolveTargetInfo(cmd.Context(), a.EC2Client, srcInstance)
				if resolveErr != nil {
					return fmt.Errorf("resolve source instance: %w", resolveErr)
				}
				if opts.dryRun {
					return printCpDryRun(cmd, a, "download", target, args[0], args[1], useS3, opts.via, 0)
				}
				transferOpts.Progress = progressReporter(cmd, a.Config.Output, "Downloading")
				if useS3 {
					result, err = ssmlib.DownloadViaS3WithOptions(cmd.Context(), a.SSMClient, a.S3Client, target, srcPath, dstPath, staging, opts.keepStaging, a.Config.Timeout, transferOpts)
				} else {
					result, err = ssmlib.DownloadWithOptions(cmd.Context(), a.SSMClient, target, srcPath, dstPath, a.Config.Timeout, transferOpts)
				}

			case !srcRemote && dstRemote:
				target, resolveErr := ssmlib.ResolveTargetInfo(cmd.Context(), a.EC2Client, dstInstance)
				if resolveErr != nil {
					return fmt.Errorf("resolve destination instance: %w", resolveErr)
				}
				if opts.dryRun {
					localBytes := int64(0)
					if info, statErr := os.Stat(srcPath); statErr == nil {
						localBytes = info.Size()
					}
					return printCpDryRun(cmd, a, "upload", target, args[0], args[1], useS3, opts.via, localBytes)
				}
				transferOpts.Progress = progressReporter(cmd, a.Config.Output, "Uploading")
				if useS3 {
					result, err = ssmlib.UploadViaS3WithOptions(cmd.Context(), a.SSMClient, a.S3Client, target, srcPath, dstPath, staging, opts.keepStaging, a.Config.Timeout, transferOpts)
				} else {
					result, err = ssmlib.UploadWithOptions(cmd.Context(), a.SSMClient, target, srcPath, dstPath, a.Config.Timeout, transferOpts)
				}

			default:
				return fmt.Errorf("exactly one of src or dst must be a remote path (e.g. my-server:/tmp/file.txt)")
			}
			if err != nil {
				return fmt.Errorf("transfer: %w", err)
			}
			if a.Config.Output == "json" {
				return a.Printer.Print(result)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&opts.via, "via", "", "Stage the transfer through S3 (e.g. s3://my-bucket/tmp) to lift SSM payload size limits")
	cmd.Flags().BoolVar(&opts.keepStaging, "keep-staging", false, "Keep the S3 staging object after a successful transfer (only valid with --via)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Resolve the target and preview the transfer without copying anything")

	return cmd
}

// printCpDryRun resolves and prints a preview of a cp transfer without
// performing it. localBytes is the local file's size for uploads (0 for
// downloads, where it can't be known without executing a remote command).
func printCpDryRun(cmd *cobra.Command, a *app.App, direction string, target ssmlib.TargetInfo, source, destination string, useS3 bool, via string, localBytes int64) error {
	out := cpDryRunOutput{
		DryRun:      true,
		Direction:   direction,
		InstanceID:  target.InstanceID,
		Source:      source,
		Destination: destination,
		Via:         "ssm",
		LocalBytes:  localBytes,
	}
	if useS3 {
		out.Via = "s3"
		out.StagingURL = via
	}
	if direction == "upload" && !useS3 && localBytes > approxInBandUploadLimit {
		out.Warning = fmt.Sprintf("file is %.1f MB, exceeding the ~2MB in-band transfer limit; use --via s3://bucket/prefix", float64(localBytes)/(1024*1024))
	}

	if a.Config.Output == "json" {
		if err := a.Printer.Print(out); err != nil {
			return fmt.Errorf("write output: %w", err)
		}
		return nil
	}

	method := "in-band SSM transfer"
	if useS3 {
		method = fmt.Sprintf("S3 staging (%s)", via)
	}
	sizeNote := ""
	if direction == "upload" {
		sizeNote = fmt.Sprintf(" (%d bytes)", localBytes)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Dry run: would %s %s%s to %s via %s\n", direction, source, sizeNote, destination, method); err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	if out.Warning != "" {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "warning: %s\n", out.Warning); err != nil {
			return fmt.Errorf("write output: %w", err)
		}
	}
	return nil
}
