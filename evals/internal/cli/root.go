// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package cli implements the imgevals command line.
package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
)

// Version identifies the binary. Set at build time with
// -ldflags "-X main.GitSHA=$(git rev-parse HEAD)"; "dev" otherwise. It
// is recorded as harness_sha on every run.
var Version = "dev"

// stdout is where commands print results; tests replace it.
var stdout io.Writer = os.Stdout

// Run dispatches a command line (without the program name).
func Run(args []string) error {
	fs := flag.NewFlagSet("imgevals", flag.ContinueOnError)
	showVersion := fs.Bool("version", false, "print version and exit")
	fs.Usage = func() { printUsage(fs) }

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Fprintf(stdout, "imgevals %s\n", Version)
		return nil
	}

	cmd := fs.Arg(0)
	rest := fs.Args()[min(1, len(fs.Args())):]

	switch cmd {
	case "harvest":
		return runHarvest(rest)
	case "run":
		return runSweep(rest)
	case "version":
		fmt.Fprintf(stdout, "imgevals %s\n", Version)
		return nil
	case "", "help":
		printUsage(fs)
		return nil
	default:
		return fmt.Errorf("unknown command: %s (try: imgevals help)", cmd)
	}
}

func printUsage(fs *flag.FlagSet) {
	fmt.Fprintf(fs.Output(), `imgevals: replay image-generation requests across providers and compare the results

Usage:
  imgevals run [flags] <sweep.yaml>     run a sweep and write a side-by-side report
  imgevals harvest [flags]              build an eval set from dispatcher events
  imgevals version                      print version

Run "imgevals run -h" or "imgevals harvest -h" for flags.
`)
}

// parseWithPositional parses flags that may appear before or after a
// single positional argument ("run -x a.yaml" and "run a.yaml -x").
func parseWithPositional(fs *flag.FlagSet, args []string) (string, error) {
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() == 0 {
		return "", nil
	}
	pos := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	return pos, nil
}
