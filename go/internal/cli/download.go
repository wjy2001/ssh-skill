package cli

import (
	"context"

	"ssh-skill/internal/ssh"
	"ssh-skill/internal/types"
)

func cmdDownload(args []string) error {
	return runTransferCommand(args, transferCommand{
		action: "download", progress: "Downloading", verb: "Downloaded", prep: "from",
		transfer: func(ctx context.Context, cfg *types.ServerConfig, local, remote string, opts ssh.TransferOptions, onProgress types.ProgressCallback) (*types.FileTransferResult, error) {
			return ssh.DownloadWithOptions(ctx, cfg, remote, local, opts, onProgress)
		},
	})
}
