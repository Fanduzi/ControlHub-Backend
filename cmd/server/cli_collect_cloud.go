package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/fan/controlhub/internal/opscli"
)

func dispatchCollectCloud(args []string, stdout, stderr io.Writer, runners cliRunners) (bool, int) {
	cfg, err := opscli.ParseCollectCloudFlags(args, runners.getenv, stderr)
	if err != nil {
		var usageErr *opscli.CollectHealthUsageError
		if errors.As(err, &usageErr) {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 2
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return true, 1
	}
	collector := runners.runCollectCloud
	if collector == nil {
		collector = opscli.RunCollectCloud
	}
	if _, err := collector(context.Background(), cfg, stdout); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return true, 1
	}
	return true, 0
}
