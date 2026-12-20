// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux || windows

package taskrunner

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	pstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
)

const logmonBystanderEnv = "NORCA_TEST_LOGMON_BYSTANDER"

// TestLogmonBystander is the process of TestLogmonHook_StoredPidOfAnotherProcess
// that is not a logmon: it runs until its stdin is closed.
func TestLogmonBystander(t *testing.T) {
	if os.Getenv(logmonBystanderEnv) == "" {
		t.Skip("runs as the bystander of TestLogmonHook_StoredPidOfAnotherProcess")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// TestLogmonHook_StoredPidOfAnotherProcess restarts the logmon hook of a task
// (a new hook, as after a client restart) with a stored logmon config whose
// address answers but whose PID belongs to another process now. The hook
// must start a logmon of its own, and stopping it must leave the other
// process alone.
func TestLogmonHook_StoredPidOfAnotherProcess(t *testing.T) {
	alloc := mock.BatchAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	logger := testlog.HCLogger(t)
	runner := &TaskRunner{logmonHookConfig: newLogMonHookConfig(task.Name, task.LogConfig, t.TempDir())}

	// the logmon of the first run; its address keeps answering
	first := newLogMonHook(runner, logger)
	var firstResp interfaces.TaskPrestartResponse
	if err := first.Prestart(context.Background(), &interfaces.TaskPrestartRequest{Task: task}, &firstResp); err != nil {
		t.Fatalf("first prestart: %v", err)
	}
	t.Cleanup(func() { _ = first.Stop(context.Background(), &interfaces.TaskStopRequest{}, nil) })

	bystander := exec.Command(os.Args[0], "-test.run=^TestLogmonBystander$")
	bystander.Env = append(os.Environ(), logmonBystanderEnv+"=1")
	stdin, err := bystander.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := bystander.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = bystander.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		<-exited
	})

	// the stored config names the PID of the bystander now
	var stored pstructs.ReattachConfig
	if err := json.Unmarshal([]byte(firstResp.State[logmonReattachKey]), &stored); err != nil {
		t.Fatal(err)
	}
	stored.Pid = bystander.Process.Pid
	raw, err := json.Marshal(&stored)
	if err != nil {
		t.Fatal(err)
	}

	second := newLogMonHook(runner, logger)
	var resp interfaces.TaskPrestartResponse
	req := &interfaces.TaskPrestartRequest{Task: task, PreviousState: map[string]string{logmonReattachKey: string(raw)}}
	if err := second.Prestart(context.Background(), req, &resp); err != nil {
		t.Fatalf("prestart with the stored config: %v", err)
	}
	var now pstructs.ReattachConfig
	if err := json.Unmarshal([]byte(resp.State[logmonReattachKey]), &now); err != nil {
		t.Fatal(err)
	}
	if err := second.Stop(context.Background(), &interfaces.TaskStopRequest{ExistingState: resp.State}, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}

	select {
	case <-exited:
		t.Fatal("stopping the logmon hook killed a process that is not a logmon")
	case <-time.After(500 * time.Millisecond):
	}
	if now.Pid == bystander.Process.Pid {
		t.Fatalf("the hook took the process %d for its logmon", now.Pid)
	}
}
