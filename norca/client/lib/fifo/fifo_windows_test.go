// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fifo

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/shoenig/test/must"
)

// Close ends the wait of a reader whose writer never came.
func TestClose_ReaderWaits(t *testing.T) {
	open, err := CreateAndRead("//./pipe/" + uuid.Generate()[:8])
	must.NoError(t, err)
	reader, err := open()
	must.NoError(t, err)

	readDone := make(chan error, 1)
	go func() {
		_, err := reader.Read(make([]byte, 1))
		readDone <- err
	}()
	time.Sleep(200 * time.Millisecond) // the reader waits in Accept

	closeDone := make(chan error, 1)
	go func() { closeDone <- reader.Close() }()
	for name, done := range map[string]chan error{"close": closeDone, "read": readDone} {
		select {
		case err := <-done:
			must.Eq(t, name == "read", err != nil)
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s still waits for a writer", name)
		}
	}
}
