// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Command rigger is the tool of an author of Norca modules and stacks: it
// writes, checks, tests, renders, signs and publishes them, and changes no
// cluster. The commands that talk to a cluster run as "norca rigger"; typed
// here, each prints that command and exits with 1.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/bacanoo-io/norca/rigger/cli/command"
	"github.com/bacanoo-io/norca/rigger/cli/internal/examplesgen"
	"github.com/bacanoo-io/norca/rigger/cli/internal/operatorinit"
	"github.com/bacanoo-io/norca/rigger/httplog"
)

func main() {
	log.SetOutput(httplog.Writer(os.Stderr))

	ctx, stop := signalContext()
	// The generators are commands of this program only: "norca rigger" runs
	// the same commands without them.
	code := command.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, operatorinit.Command(), examplesgen.Command())

	stop()
	os.Exit(code)
}

// signalContext is the context of the commands: done at the first
// interrupt (Ctrl-C) or SIGTERM, so that a command stops what it does and
// says what it left. The signals are handed back to the system before the
// context is done: the second one ends the program, as a command that does
// not stop is ended by a user who presses Ctrl-C again (review 2026-11-28
// R75). stop releases the signals too.
func signalContext() (ctx context.Context, stop context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	go func() {
		select {
		case <-signals:
		case <-ctx.Done():
		}

		signal.Stop(signals)
		cancel()
	}()

	return ctx, cancel
}
