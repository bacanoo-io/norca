// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package pluginutils holds what all users of go-plugin share.
package pluginutils

import (
	"os"
	"strconv"
	"time"

	plugin "github.com/hashicorp/go-plugin"
)

const (
	// askTime is how long a plugin process may take to end by itself.
	askTime = 5 * time.Second

	// killTime is how long Kill waits for the end of a process it killed. One
	// that waits for a disk ends only when the disk answers.
	killTime = 5 * time.Second
)

// Kill ends the process of a plugin and reports whether it has ended. It
// returns after 10 seconds at the latest.
//
// Client.Kill asks the process over gRPC to end before it kills it, and waits
// for the answer without a limit. A process that stands still gives none, so
// it was never killed, and its caller waited for good, often with a lock held.
func Kill(client *plugin.Client) bool {
	return kill(client, askTime, killTime)
}

func kill(client *plugin.Client, ask, wait time.Duration) bool {
	// Found while the process is known to be the plugin: the process is held
	// by a handle from here on, not by an ID that another one can get.
	process := processOf(client)
	if process != nil {
		defer func() { _ = process.Release() }()
	}

	ended := make(chan struct{})
	go func() {
		defer close(ended)
		client.Kill()
	}()
	if endsWithin(ended, ask) {
		return true
	}
	if process != nil {
		_ = process.Kill() // an error says that it has ended
	}
	return endsWithin(ended, wait)
}

// processOf returns the process of a plugin, nil when it has none.
func processOf(client *plugin.Client) *os.Process {
	if client.Exited() {
		return nil
	}
	// The ID is "0" when the process could not be started, and empty when
	// nothing was.
	pid, err := strconv.Atoi(client.ID())
	if err != nil || pid <= 0 {
		return nil
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	return process
}

func endsWithin(ended <-chan struct{}, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ended:
		return true
	case <-timer.C:
		return false
	}
}
