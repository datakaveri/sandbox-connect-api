package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"sandbox-backend-service/internal/filesconnect"
	"sandbox-backend-service/internal/output"
	"sandbox-backend-service/internal/outputdeliver"
)

// deliver implements "output-uploader deliver": it copies one approved output
// into the workspace volume using the output-scoped FILE_DELIVERY_TOKEN.
func deliver(args []string) error {
	flags := flag.NewFlagSet("deliver", flag.ContinueOnError)
	volume := flags.String("volume", "/mnt/workspace", "workspace volume mount")
	id := flags.String("output-id", "", "trusted output ID")
	prefix := flags.String("review-prefix", "", "trusted review prefix")
	limits := output.Limits{}
	limitFlags(flags, &limits)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *id == "" || *prefix == "" || flags.NArg() != 0 || limits.Validate() != nil {
		return fmt.Errorf("invalid delivery arguments")
	}
	client, err := filesconnect.NewUploadClient(filesconnect.Config{
		BaseURL: os.Getenv("FILE_SERVICE_BASE_URL"), ServiceToken: os.Getenv("FILE_DELIVERY_TOKEN"),
		Timeout: time.Minute, Limits: limits,
	})
	if err != nil {
		return err
	}
	// The workflow deadline bounds the run.
	return outputdeliver.Deliverer{Service: client, LogOutput: os.Stdout}.
		Run(context.Background(), *volume, *id, *prefix)
}

func limitFlags(flags *flag.FlagSet, limits *output.Limits) {
	flags.IntVar(&limits.MaxManifestBytes, "max-manifest-bytes", 262144, "manifest byte limit")
	flags.IntVar(&limits.MaxManifestFiles, "max-files", output.DefaultMaxManifestFiles, "file count limit")
	flags.Int64Var(&limits.MaxFileBytes, "max-file-bytes", output.DefaultMaxFileBytes, "file byte limit")
	flags.Int64Var(&limits.MaxOutputBytes, "max-output-bytes", output.DefaultMaxOutputBytes, "total byte limit")
}
