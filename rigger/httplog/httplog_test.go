// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package httplog_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/rigger/httplog"
)

const secret = "s3cret"

// lines gives each line that is written to a test.
type lines chan string

func (l lines) Write(p []byte) (int, error) {
	l <- string(p)

	return len(p), nil
}

// A server that goes on after its answer has what it was asked with. The log
// says that it did, and not what came.
func TestWriter_AnswerWithoutARequest(t *testing.T) { //nolint:paralleltest // it changes the log of the program
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() //nolint:errcheck // a test listener

	more := make(chan struct{})

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close() //nolint:errcheck // a test server

		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}

		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")

		<-more

		_, _ = io.WriteString(conn, req.Header.Get("Authorization")+"\r\n")
	}()

	written := make(lines, 1)
	output, flags := log.Writer(), log.Flags()

	log.SetOutput(httplog.Writer(written))
	log.SetFlags(log.LstdFlags)

	defer func() { log.SetOutput(output); log.SetFlags(flags) }()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", secret)

	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	close(more)

	select {
	case line := <-written:
		if strings.Contains(line, secret) || !strings.HasSuffix(line, " Unsolicited response received on idle HTTP channel\n") {
			t.Errorf("the log has %q, want only that something came", line)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("net/http wrote nothing to the log: is its text another one now?")
	}
}

type broken struct{ err error }

func (b broken) Write([]byte) (int, error) { return 0, b.err }

func TestWriter_OtherLines(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	for _, line := range []string{"[WARN] a line\n", "", "no end"} {
		out.Reset()

		if n, err := httplog.Writer(&out).Write([]byte(line)); n != len(line) || err != nil || out.String() != line {
			t.Errorf("Write(%q) = %d, %v and wrote %q", line, n, err, out.String())
		}
	}

	full := errors.New("full")
	if _, err := httplog.Writer(broken{full}).Write([]byte("Unsolicited response received on idle HTTP channel starting with")); !errors.Is(err, full) {
		t.Errorf("Write() = %v, want the error of the writer", err)
	}
}
