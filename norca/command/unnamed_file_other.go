// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package command

import "os"

// openUnnamedFile makes a temporary file that is gone when it is closed, and when the process ends
// in whatever way. Its name is removed before anything is written: only the open file is left.
func openUnnamedFile(prefix string) (*os.File, error) {
	f, err := os.CreateTemp("", prefix+"*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
