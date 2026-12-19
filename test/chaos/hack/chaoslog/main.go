// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

// Command chaoslog summarizes the logs of the jobs of the chaos suite: for every kind of window, the worst usage
// of each client limit (gap, failed writes, failed in a row) and how many windows used more than a fraction of
// a limit or all of it, and how long the recoveries took. It is how the limits are calibrated and the
// recoveries bounded (redkey-operator#160 and #161), with the log of the job as the only input. It also lists the
// anomalies that the specs found in the logs of Robin and Redis (ANOMALY lines), and the windows that used more than
// the hot fraction of a limit (redkey-operator#211):
//
//	gh run view <run> --log                       (or the log that the Summary of the job links to)
//	go run ./test/chaos/hack/chaoslog job1.log job2.log
//	go run ./test/chaos/hack/chaoslog -hot 0.5 -over=false < job.log
//	go run ./test/chaos/hack/chaoslog -report anomalies job.log
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/inditextech/redkey-operator/test/chaos/framework"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chaoslog", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hot := fs.Float64("hot", 0.7, "fraction of a limit above which a window counts as hot")
	over := fs.Bool("over", true, "list the windows that used more than a limit")
	recovery := fs.Bool("recovery", true, "print how long the recoveries took")
	report := fs.String("report", "all", "what to print: limits (usage and recoveries), anomalies (anomalies of the "+
		"logs and hot windows) or all")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *report != "all" && *report != "limits" && *report != "anomalies" {
		say(stderr, "-report is not all, limits or anomalies: %s\n", *report)
		return 2
	}

	var summary framework.LogSummary
	if fs.NArg() == 0 {
		if err := summary.ReadChaosLog(stdin); err != nil {
			say(stderr, "reading the log: %v\n", err)
			return 1
		}
	}
	for _, path := range fs.Args() {
		if err := readFile(&summary, path); err != nil {
			say(stderr, "%v\n", err)
			return 1
		}
	}

	if *report != "anomalies" {
		say(stdout, "## Client limits: worst usage per kind of window (%d windows)\n\n%s\n",
			len(summary.Windows), summary.UsageTable(*hot))
		if *over {
			say(stdout, "## Windows over a limit\n\n%s\n", summary.OverTable())
		}
		if *recovery {
			say(stdout, "## Recovery: time back since the first fault, time waited and exposure of a shard without "+
				"a linked replica (%d windows)\n\n%s\n", len(summary.Recoveries), summary.RecoveryTable())
		}
	}
	if *report != "limits" {
		say(stdout, "## Anomalies in the logs of Robin and Redis\n\n%s\n", summary.AnomalyTable())
		say(stdout, "## Windows over %.0f %% of a limit\n\n%s", 100**hot, summary.HotTable(*hot))
	}
	return 0
}

// say writes to a stream of the command; there is nobody to tell if that fails.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func readFile(summary *framework.LogSummary, path string) error {
	f, err := os.Open(path) //nolint:gosec // the path is an argument of a command of the developer
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := summary.ReadChaosLog(f); err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	return nil
}
