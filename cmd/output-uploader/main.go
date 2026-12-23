package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sandbox-backend-service/internal/filesconnect"
	"sandbox-backend-service/internal/output"
	"sandbox-backend-service/internal/outputupload"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "deliver" {
		if err := deliver(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	workspace := flag.String("workspace", "/workspace", "scratch directory")
	id := flag.String("output-id", "", "trusted output ID")
	prefix := flag.String("review-prefix", "", "trusted review prefix")
	manifest := flag.String("manifest", "/workspace/manifest.json", "manifest destination")
	csvOnly := flag.Bool("csv-only", true, "require CSV deliverables")
	limits := output.Limits{}
	limitFlags(flag.CommandLine, &limits)
	flag.Parse()
	if *id == "" || !*csvOnly || flag.NArg() != 0 || limits.Validate() != nil {
		fmt.Fprintln(os.Stderr, "invalid upload arguments")
		os.Exit(1)
	}
	client, err := filesconnect.NewUploadClient(filesconnect.Config{BaseURL: os.Getenv("FILE_SERVICE_BASE_URL"), ServiceToken: os.Getenv("FILE_SERVICE_TOKEN"), Timeout: time.Minute, Limits: limits})
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		err = (outputupload.Uploader{Service: client, Limits: limits, LogOutput: os.Stdout}).Run(ctx, *workspace, *id, *prefix, *manifest)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
