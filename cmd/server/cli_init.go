package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/fan/controlhub/internal/opscli"
)

func dispatchInit(args []string, stdout, stderr io.Writer, runners cliRunners) (bool, int) {
	cfg, err := opscli.ParseInitFlags(args, stderr)
	if err != nil {
		var usageErr *opscli.InitUsageError
		if errors.As(err, &usageErr) {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return true, 2
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return true, 1
	}
	run := runners.runInit
	if run == nil {
		run = opscli.RunInit
	}
	if _, err := run(cfg, stdout); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return true, 1
	}
	return true, 0
}
