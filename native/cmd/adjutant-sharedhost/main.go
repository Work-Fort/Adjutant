// SPDX-License-Identifier: Apache-2.0

// Command adjutant-sharedhost runs many agents in one process without a shell:
// see README.md, "Shared host", and package pkg/sharedhost.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// version is set by the image build.
var version = "dev"

// closeTimeout is how long the sessions may take to stop.
const closeTimeout = 20 * time.Second

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	log.SetPrefix("adjutant-sharedhost: ")
	err := run(ctx, os.Args[1:], os.Stdout, reload, log.Printf)
	switch {
	case errors.Is(err, flag.ErrHelp):
	case errors.As(err, new(usageError)):
		log.Print(err)
		os.Exit(2)
	case err != nil:
		log.Print(err)
		os.Exit(1)
	}
}

// usageError is a wrong command line or configuration.
type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

// run runs the daemon until ctx is done. Each value from reload makes it read
// the configuration again.
func run(ctx context.Context, args []string, stdout io.Writer, reload <-chan os.Signal, logf func(string, ...any)) error {
	flags := flag.NewFlagSet("adjutant-sharedhost", flag.ContinueOnError)
	path := flags.String("config", os.Getenv("ADJUTANT_SHAREDHOST_CONFIG"), "JSON configuration `file` ($ADJUTANT_SHAREDHOST_CONFIG)")
	stateDir := flags.String("state-dir", os.Getenv("ADJUTANT_SHAREDHOST_STATE_DIR"), "`directory` for pending messages, handoff notes and cursors; without it they are kept in memory and nothing is written to disk ($ADJUTANT_SHAREDHOST_STATE_DIR)")
	check := flags.Bool("check", false, "check the configuration and exit")
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err}
	}
	switch {
	case *showVersion:
		_, err := fmt.Fprintln(stdout, version)
		return err
	case flags.NArg() > 0:
		return usageError{fmt.Errorf("unexpected argument %q", flags.Arg(0))}
	case *path == "":
		return usageError{errors.New("-config is required")}
	}
	conf, err := loadConfig(*path)
	if err != nil {
		return usageError{err}
	}
	if *check {
		_, err := fmt.Fprintf(stdout, "%s: ok, %d agent(s)\n", *path, len(conf.Agents))
		return err
	}

	if *stateDir == "" {
		logf("no state directory: pending messages and handoff notes are lost when this process ends")
	}
	d, err := newDaemon(*stateDir, logf)
	if err != nil {
		return err
	}
	d.apply(ctx, conf)
	if err := d.host.ResumePending(ctx); err != nil {
		logf("reading the pending messages: %v", err)
	}
	logf("version %s, %d agent(s)", version, len(conf.Agents))
	for {
		select {
		case <-ctx.Done():
			logf("stopping")
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
			defer cancel()
			return d.close(closeCtx)
		case <-reload:
			conf, err := loadConfig(*path)
			if err != nil {
				logf("keeping the old configuration: %v", err)
				continue
			}
			d.apply(ctx, conf)
			logf("configuration reloaded, %d agent(s)", len(conf.Agents))
		}
	}
}
