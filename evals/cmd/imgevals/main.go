// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Command imgevals replays image-generation requests across providers
// and writes a side-by-side comparison report.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/cli"
)

// GitSHA is stamped at build time with
// -ldflags "-X main.GitSHA=$(git rev-parse HEAD)". It defaults to "dev"
// for plain go build / go run, and becomes cli.Version, which every run
// records as harness_sha.
var GitSHA = "dev"

func main() {
	if GitSHA != "dev" {
		cli.Version = GitSHA
	}
	if err := cli.Run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
