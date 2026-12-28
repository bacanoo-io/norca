// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fifo

import (
	"errors"
	"io"
)

// HoldReader is for the fifos of Unix: a named pipe of Windows ends with the process that
// made it.
func HoldReader(string) (io.Closer, error) { return nil, errors.ErrUnsupported }

// HoldWriter is for the fifos of Unix, see HoldReader.
func HoldWriter(string) (io.Closer, error) { return nil, errors.ErrUnsupported }
