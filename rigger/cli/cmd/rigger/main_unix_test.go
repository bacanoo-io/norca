// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// childEnv makes the test binary the child of TestSignalContext_SecondInterrupt.
const childEnv = "RIGGER_TEST_SIGNAL_CHILD"

// The first interrupt ends the context of the commands, which may take a
// while to stop; the second ends the program (review 2026-11-28 R75).
func TestSignalContext_SecondInterrupt(t *testing.T) {
	if os.Getenv(childEnv) == "1" {
		ctx, stop := signalContext()
		defer stop()

		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("cancelled")
		time.Sleep(time.Minute) // a command that does not end

		return
	}

	t.Parallel()

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSignalContext_SecondInterrupt$") //nolint:gosec // G204: the test binary

	cmd.Env = append(os.Environ(), childEnv+"=1")

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	lines := bufio.NewScanner(out)

	expect := func(want string) {
		t.Helper()

		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("the child wrote %q (%v), want %q", lines.Text(), lines.Err(), want)
		}
	}

	expect("ready")

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}

	expect("cancelled")

	start := time.Now()

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}

	err = cmd.Wait()

	var exit *exec.ExitError
	if !errors.As(err, &exit) || time.Since(start) > 10*time.Second {
		t.Fatalf("the child ended with %v after %v, want the end of a signal at once", err, time.Since(start))
	}

	if status, ok := exit.Sys().(syscall.WaitStatus); !ok || !status.Signaled() || status.Signal() != syscall.SIGINT {
		t.Errorf("the child ended with %v, want SIGINT", err)
	}
}
