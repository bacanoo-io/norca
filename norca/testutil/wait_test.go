// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package testutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

// Many tests check the error of a wait only with require.NoError, so a wait
// that gives up must have an error, also when the condition named none.
func TestWait_GivesUpWithError(t *testing.T) {
	never := func() (bool, error) { return false, nil }
	waits := map[string]func(testFn, errorFn){
		"WaitForResultRetries": func(test testFn, failed errorFn) {
			WaitForResultRetries(2, test, failed)
		},
		"WaitForResultRetries without a try": func(test testFn, failed errorFn) {
			WaitForResultRetries(0, test, failed)
		},
		"WaitForResultUntil": func(test testFn, failed errorFn) {
			WaitForResultUntil(30*time.Millisecond, test, failed)
		},
		"AssertUntil": func(test testFn, failed errorFn) {
			AssertUntil(30*time.Millisecond, test, failed)
		},
	}
	for name, wait := range waits {
		t.Run(name, func(t *testing.T) {
			calls := 0
			wait(never, func(err error) {
				calls++
				must.Error(t, err)
			})
			must.Eq(t, 1, calls)
		})
	}
}

func TestWait_KeepsErrorOfCondition(t *testing.T) {
	reason := errors.New("not yet")
	test := func() (bool, error) { return false, reason }
	check := func(err error) { must.ErrorIs(t, err, reason) }

	WaitForResultRetries(2, test, check)
	WaitForResultUntil(30*time.Millisecond, test, check)
	AssertUntil(30*time.Millisecond, test, check)
}

func TestWait_SuccessCallsNoError(t *testing.T) {
	test := func() (bool, error) { return true, errors.New("ignored") }
	failed := func(err error) { t.Errorf("called with %v", err) }

	WaitForResultRetries(2, test, failed)
	WaitForResultUntil(30*time.Millisecond, test, failed)
	AssertUntil(30*time.Millisecond, test, failed)
}

func TestWait_WaitForFilesUntil(t *testing.T) {

	N := 10

	tmpDir := t.TempDir()

	var files []string
	for i := 1; i < N; i++ {
		files = append(files, filepath.Join(
			tmpDir, fmt.Sprintf("test%d.txt", i),
		))
	}

	go func() {
		for _, file := range files {
			t.Logf("Creating file %s ...", file)
			fh, createErr := os.Create(file)
			require.NoError(t, createErr)

			closeErr := fh.Close()
			require.NoError(t, closeErr)
			require.FileExists(t, file)

			time.Sleep(250 * time.Millisecond)
		}
	}()

	duration := 5 * time.Second
	t.Log("Waiting 5 seconds for files ...")
	WaitForFilesUntil(t, files, duration)
}
