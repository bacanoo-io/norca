// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
)

const consoleAllocID = "26470238-5cf2-438f-8772-dc67cfb0705c"

// consoleServer is an agent with one allocation. It answers what was typed, and closes with a
// reason after an "x".
type consoleServer struct {
	url   string
	tasks []*api.Task
	typed chan string // all that was typed, at the end of a session
	query chan string

	// silent is a path at which the agent takes a request and does not answer it.
	silent string
	asked  chan struct{} // has an element for each request at silent
}

func newConsoleServer(t *testing.T, tasks ...*api.Task) *consoleServer {
	s := &consoleServer{tasks: tasks, typed: make(chan string, 1), query: make(chan string, 1), asked: make(chan struct{}, 10)}
	mux := http.NewServeMux()
	alloc := api.Allocation{ID: consoleAllocID, Namespace: "prod", NodeID: "node", TaskGroup: "vm",
		Job: &api.Job{ID: pointer.Of("job"), TaskGroups: []*api.TaskGroup{{Name: pointer.Of("vm"), Tasks: tasks}}}}
	mux.HandleFunc("/v1/allocations", func(w http.ResponseWriter, r *http.Request) {
		found := []*api.AllocationListStub{}
		if strings.HasPrefix(consoleAllocID, r.URL.Query().Get("prefix")) {
			found = append(found, &api.AllocationListStub{ID: consoleAllocID, Namespace: "prod"})
		}
		_ = json.NewEncoder(w).Encode(found)
	})
	mux.HandleFunc("/v1/allocation/"+consoleAllocID, func(w http.ResponseWriter, r *http.Request) {
		// The right to read can be for the namespace of the allocation alone
		if r.URL.Query().Get("namespace") != "prod" {
			http.Error(w, "Permission denied", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(alloc)
	})
	mux.HandleFunc("/v1/client/allocation/"+consoleAllocID+"/console", func(w http.ResponseWriter, r *http.Request) {
		s.query <- r.URL.Query().Get("task") + " " + r.URL.Query().Get("take_over")
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		typed := ""
		defer func() { s.typed <- typed }()
		for {
			var in api.ExecStreamingInput
			if conn.ReadJSON(&in) != nil {
				return
			}
			if in.Stdin == nil || len(in.Stdin.Data) == 0 {
				continue
			}
			typed += string(in.Stdin.Data)
			_ = conn.WriteJSON(api.ExecStreamingOutput{Stdout: &api.ExecStreamingIOOperation{Data: in.Stdin.Data}})
			if reason, ok := strings.CutPrefix(string(in.Stdin.Data), "end:"); ok {
				_ = conn.WriteMessage(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason))
				return
			}
		}
	})
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.silent != "" && strings.HasPrefix(r.URL.Path, s.silent) {
			s.asked <- struct{}{}
			<-done
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(done) }) // before srv.Close
	s.url = srv.URL
	return s
}

// terminal is a user who types one text after the other, each when the answer to the one before
// is there, and then nothing more.
type terminal struct {
	keys    []string
	answers chan string
	closed  chan struct{}
	out     strings.Builder
	typed   int
}

func (u *terminal) Read(p []byte) (int, error) {
	if u.typed > 0 {
		<-u.answers
	}
	if u.typed == len(u.keys) {
		<-u.closed
		return 0, io.EOF
	}
	u.typed++
	return copy(p, u.keys[u.typed-1]), nil
}

func (u *terminal) Write(p []byte) (int, error) {
	defer func() { u.answers <- string(p) }()
	return u.out.Write(p)
}

type consoleRun struct {
	code     int
	out, ui  string
	restores int
}

func (s *consoleServer) run(t *testing.T, args []string, keys ...string) (r consoleRun) {
	t.Helper()
	ui := cli.NewMockUi()
	user := &terminal{keys: keys, answers: make(chan string, 10), closed: make(chan struct{})}
	defer close(user.closed)
	cmd := &VMConsoleCommand{Meta: Meta{Ui: ui}, Stdin: user, Stdout: user,
		rawTerminal: func(io.Reader, io.Writer) (func(), error) {
			return func() { r.restores++ }, nil
		}}
	r.code = cmd.Run(append([]string{"-address=" + s.url}, args...))
	r.out, r.ui = user.out.String(), ui.OutputWriter.String()+ui.ErrorWriter.String()
	return r
}

func vmTask(name string) *api.Task { return &api.Task{Name: name, Driver: "vm"} }

// Ctrl+] ends the session, and each other key goes to the guest. The terminal is as before.
func TestVMConsoleCommand_Escape(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		keys []string
		want string
	}{
		"alone":      {[]string{"root\r", "\x1d"}, "root\r"},
		"first":      {[]string{"\x1d"}, ""},
		"other keys": {[]string{"\x03", "\x04", "~.", "\r~.", "\x1b[A", "\x1d"}, "\x03\x04~.\r~.\x1b[A"},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			s := newConsoleServer(t, vmTask("vm"))
			r := s.run(t, []string{consoleAllocID[:8]}, tc.keys...)
			must.Zero(t, r.code)
			must.Eq(t, tc.want, <-s.typed)
			must.Eq(t, "vm false", <-s.query)
			must.StrContains(t, r.ui, "Ctrl+]")
			must.StrContains(t, r.ui, "The VM goes on")
			must.Eq(t, 1, r.restores)
		})
	}
}

// Ctrl+] can stand anywhere in what is read, and what was typed before it goes out.
func TestConsoleKeys(t *testing.T) {
	ci.Parallel(t)
	for text, want := range map[string]string{"\x1d": "", "ab\x1dcd\x1d": "ab", "\x1dcd": "", "ab": "ab", "\x1d\x1d": ""} {
		keys := &consoleKeys{in: strings.NewReader(text), left: make(chan struct{})}
		got, err := io.ReadAll(keys)
		must.NoError(t, err)
		must.Eq(t, want, string(got))
		select {
		case <-keys.left:
			must.StrContains(t, text, "\x1d")
		default:
			must.Eq(t, want, text)
		}
		n, err := keys.Read(make([]byte, 1))
		must.Zero(t, n)
		must.ErrorIs(t, err, io.EOF)
	}
}

// While the command connects the terminal is as it was, so that Ctrl+C is a signal and ends the
// command at once.
func TestVMConsoleCommand_Connecting(t *testing.T) {
	ci.Parallel(t)
	for name, silent := range map[string]string{
		"the node is looked up":   "/v1/node/",
		"the connection is asked": "/v1/client/allocation/",
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			s := newConsoleServer(t, vmTask("vm"))
			s.silent = silent
			raws, reads := 0, 0
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			ui := cli.NewMockUi()
			cmd := &VMConsoleCommand{Meta: Meta{Ui: ui}, Stdout: io.Discard,
				Stdin: readerFunc(func([]byte) (int, error) { reads++; return 0, io.EOF }),
				rawTerminal: func(io.Reader, io.Writer) (func(), error) {
					raws++
					return func() {}, nil
				},
				signals: func(context.Context) (context.Context, context.CancelFunc) { return ctx, interrupt }}
			code := make(chan int, 1)
			go func() { code <- cmd.Run([]string{"-address=" + s.url, consoleAllocID}) }()
			<-s.asked
			interrupt()
			select {
			case got := <-code:
				must.One(t, got)
			case <-time.After(10 * time.Second):
				t.Fatal("the command does not end")
			}
			must.Zero(t, raws)
			must.Zero(t, reads)
			must.StrContains(t, ui.ErrorWriter.String(), "Ctrl+C")
			must.StrContains(t, ui.ErrorWriter.String(), "Ctrl+]")
			must.StrContains(t, ui.ErrorWriter.String(), "The command was stopped")
			must.StrNotContains(t, ui.ErrorWriter.String(), "canceled")
		})
	}
}

// When the session is open, the terminal changes before the first output is on it.
func TestVMConsoleCommand_RawFirst(t *testing.T) {
	ci.Parallel(t)
	s := newConsoleServer(t, vmTask("vm"))
	var mu sync.Mutex
	var events []string
	happens := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}
	answered := make(chan struct{})
	typed := false
	ui := cli.NewMockUi()
	cmd := &VMConsoleCommand{Meta: Meta{Ui: ui},
		Stdin: readerFunc(func(p []byte) (int, error) {
			if !typed {
				typed = true
				happens("read")
				return copy(p, "x"), nil
			}
			<-answered
			return copy(p, "\x1d"), nil
		}),
		Stdout: writerFunc(func(p []byte) (int, error) {
			happens("write")
			close(answered)
			return len(p), nil
		}),
		rawTerminal: func(io.Reader, io.Writer) (func(), error) {
			happens("raw")
			return func() { happens("restore") }, nil
		}}
	must.Zero(t, cmd.Run([]string{"-address=" + s.url, consoleAllocID}))
	must.Eq(t, []string{"raw", "read", "write", "restore"}, events)
	must.StrContains(t, ui.ErrorWriter.String(), "Ctrl+]")
}

// Reading and writing begin at the same time. The first of them opens the terminal, and after the
// end nobody does.
func TestConsoleTerminal(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		use  func(*consoleTerminal)
		want int
	}{
		"output first": {func(c *consoleTerminal) { _, _ = c.Write([]byte("x")); _, _ = c.Read(make([]byte, 1)) }, 1},
		"keys first":   {func(c *consoleTerminal) { _, _ = c.Read(make([]byte, 1)); _, _ = c.Write([]byte("x")) }, 1},
		"after the end": {func(c *consoleTerminal) {
			must.NoError(t, c.close())
			_, _ = c.Write([]byte("x"))
			_, _ = c.Read(make([]byte, 1))
		}, 0},
	} {
		raws, restores := 0, 0
		c := &consoleTerminal{keys: &consoleKeys{in: strings.NewReader("ab"), left: make(chan struct{})}, setRaw: func() (func(), error) {
			raws++
			return func() { restores++ }, nil
		}}
		c.stdout = writerFunc(func(p []byte) (int, error) {
			must.Eq(t, tc.want, raws, must.Sprint(name))
			return len(p), nil
		})
		tc.use(c)
		must.NoError(t, c.close())
		must.Eq(t, tc.want, raws, must.Sprint(name))
		must.Eq(t, tc.want, restores, must.Sprint(name))
	}
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// Another end is told with its reason, and the terminal is as before.
func TestVMConsoleCommand_End(t *testing.T) {
	ci.Parallel(t)
	s := newConsoleServer(t, vmTask("vm"))
	r := s.run(t, []string{"-take-over", consoleAllocID}, "end:another client has taken over the console")
	must.One(t, r.code)
	must.Eq(t, "vm true", <-s.query)
	must.Eq(t, "end:another client has taken over the console", r.out)
	must.StrContains(t, r.ui, "another client has taken over the console")
	must.StrNotContains(t, r.ui, "-take-over")
	must.Eq(t, 1, r.restores)

	s = newConsoleServer(t, vmTask("vm"))
	r = s.run(t, []string{consoleAllocID}, "end:the console is in use")
	must.One(t, r.code)
	must.StrContains(t, r.ui, "the console is in use")
	must.StrContains(t, r.ui, "-take-over")
	must.Eq(t, 1, strings.Count(r.ui, "Ctrl+]")) // it is told before the node has allowed anything
}

func TestVMConsoleCommand_Fails(t *testing.T) {
	ci.Parallel(t)
	s := newConsoleServer(t, vmTask("vm"), &api.Task{Name: "proxy", Driver: "docker"})
	two := newConsoleServer(t, vmTask("a"), vmTask("b"))
	for name, tc := range map[string]struct {
		server *consoleServer
		args   []string
		want   string
	}{
		"no allocation":      {s, nil, "This command takes one argument"},
		"two allocations":    {s, []string{"a", "b"}, "This command takes one argument"},
		"short ID":           {s, []string{"2"}, "at least two characters"},
		"unknown allocation": {s, []string{"ff"}, `No allocation(s) with prefix or id "ff"`},
		"unknown task":       {s, []string{"-task=db", consoleAllocID}, "Could not find task named: db"},
		"two VMs":            {two, []string{consoleAllocID}, "Please specify the task"},
	} {
		r := tc.server.run(t, tc.args)
		must.One(t, r.code, must.Sprint(name))
		must.StrContains(t, r.ui, tc.want)
		must.Zero(t, r.restores)
	}

	// The only VM of a group is meant
	r := s.run(t, []string{consoleAllocID}, "\x1d")
	must.Zero(t, r.code)
	must.Eq(t, "vm false", <-s.query)

	ui := cli.NewMockUi()
	cmd := &VMConsoleCommand{Meta: Meta{Ui: ui}, Stdin: strings.NewReader(""), Stdout: io.Discard,
		rawTerminal: func(io.Reader, io.Writer) (func(), error) { return nil, errors.New("no such mode") }}
	must.One(t, cmd.Run([]string{"-address=" + s.url, consoleAllocID}))
	must.StrContains(t, ui.ErrorWriter.String(), "The session has ended: the terminal cannot be used: no such mode")
}

// What is no terminal stays as it is.
func TestRawTerminal_NoTerminal(t *testing.T) {
	ci.Parallel(t)
	restore, err := rawTerminal(strings.NewReader(""), io.Discard)
	must.NoError(t, err)
	restore()
}

func TestVMCommand_Registered(t *testing.T) {
	ci.Parallel(t)
	ui := cli.NewMockUi()
	commands := Commands(&Meta{Ui: ui}, ui)
	for _, name := range []string{"vm", "vm console"} {
		must.MapContainsKey(t, commands, name)
		cmd, err := commands[name]()
		must.NoError(t, err)
		must.StrContains(t, cmd.Help(), "norca vm")
		must.NotEq(t, "", cmd.Synopsis())
	}
}
