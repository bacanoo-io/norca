// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/moby/term"
	"github.com/posener/complete"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/api/contexts"
)

// consoleEscape is Ctrl+], which ends a session. A program in a guest hardly needs it.
const consoleEscape = 0x1d

type VMConsoleCommand struct {
	Meta

	// Tests replace these.
	Stdin       io.Reader
	Stdout      io.Writer
	rawTerminal func(stdin io.Reader, stdout io.Writer) (restore func(), err error)
	signals     func(ctx context.Context) (context.Context, context.CancelFunc)
}

func (c *VMConsoleCommand) Name() string { return "vm console" }

func (c *VMConsoleCommand) Synopsis() string { return "Log in at the serial console of a VM" }

func (c *VMConsoleCommand) Help() string {
	helpText := `
Usage: norca vm console [options] <allocation>

  This command connects your terminal with the serial console of a virtual
  machine (VM). It works also when the network of the VM does not work. First
  you see the last output of the console, up to 64 KiB. If you see no prompt,
  press Enter.

  While the command connects, Ctrl+C stops it. After that, press Ctrl+] to end
  the session. All other keys, also Ctrl+C, go to the VM.
  The VM continues to run when the session ends. Log out in the VM before you
  end the session: the VM does not notice the end, and the next user of the
  console continues where you stopped.

  Only one client at a time can use the console of a VM.

  If ACLs are enabled, this command needs a token with the 'vm-console',
  'read-job' and 'list-jobs' capabilities for the namespace of the allocation.
  No policy shorthand contains 'vm-console'. The start and the end of each
  session are in the audit log of the node, with the name of the token.

General Options:

  ` + generalOptionsUsage(usageOptsDefault) + `

Console Options:

  -task <task-name>
    The task of the VM. This option is necessary only if the allocation has
    more than one VM.

  -take-over
    End the session of another client and take the console.
`
	return strings.TrimSpace(helpText)
}

func (c *VMConsoleCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-task":      complete.PredictAnything,
			"-take-over": complete.PredictNothing,
		})
}

func (c *VMConsoleCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictFunc(func(a complete.Args) []string {
		client, err := c.Meta.Client()
		if err != nil {
			return nil
		}
		resp, _, err := client.Search().PrefixSearch(a.Last, contexts.Allocs, nil)
		if err != nil {
			return nil
		}
		return resp.Matches[contexts.Allocs]
	})
}

func (c *VMConsoleCommand) Run(args []string) int {
	var task string
	var takeOver bool
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.StringVar(&task, "task", "", "")
	flags.BoolVar(&takeOver, "take-over", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if args = flags.Args(); len(args) != 1 {
		c.Ui.Error("This command takes one argument: <allocation>")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %v", err))
		return 1
	}
	alloc, err := allocOfVM(client, args[0])
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	if task != "" {
		err = validateTaskExistsInAllocation(task, alloc)
	} else {
		task, err = lookupVMTask(alloc)
	}
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}

	// The node can still refuse the session when the connection is open, so both keys are told here
	c.Ui.Warn(fmt.Sprintf("Connecting to the console of task %q in allocation %q. Press Ctrl+C to stop.\n"+
		"When the session is open, press Ctrl+] to end it.", task, limit(alloc.ID, shortId)))
	hasLeft, err := c.connect(client, alloc, task, takeOver)
	if hasLeft {
		c.Ui.Warn("\nThe session has ended. The VM goes on.")
		return 0
	}
	if errors.Is(err, context.Canceled) {
		c.Ui.Error("\nThe command was stopped")
		return 1
	}
	c.Ui.Error(fmt.Sprintf("\nThe session has ended: %v", err))
	if strings.Contains(err.Error(), "the console is in use") {
		c.Ui.Error("Use -take-over to end the session of the other client.")
	}
	return 1
}

// connect returns when the session has ended, and true if the user has ended it. The terminal is
// as before then.
func (c *VMConsoleCommand) connect(client *api.Client, alloc *api.Allocation, task string, takeOver bool) (hasLeft bool, err error) {
	stdin, stdout, raw, signals := c.Stdin, c.Stdout, c.rawTerminal, c.signals
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	if raw == nil {
		raw = rawTerminal
	}
	if signals == nil {
		signals = func(ctx context.Context) (context.Context, context.CancelFunc) {
			return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		}
	}

	// In raw mode Ctrl+C is a key like the others, and no signal. Before that it ends the command.
	ctx, cancel := signals(context.Background())
	defer cancel()
	keys := &consoleKeys{in: stdin, left: make(chan struct{})}
	terminal := &consoleTerminal{keys: keys, stdout: stdout, setRaw: func() (func(), error) { return raw(stdin, stdout) }}
	go func() {
		select {
		case <-keys.left:
			cancel()
		case <-ctx.Done():
		}
	}()
	err = client.Allocations().Console(ctx, alloc, task, takeOver, terminal, terminal,
		&api.QueryOptions{Namespace: alloc.Namespace})
	if fault := terminal.close(); fault != nil {
		return false, fmt.Errorf("the terminal cannot be used: %w", fault)
	}
	select {
	case <-keys.left:
		return true, nil
	default:
		return false, err
	}
}

// consoleTerminal is the terminal of a session. It becomes raw when the session is open: that is
// when its keys are read or something is written for the first time. While the command connects,
// which can take long, nobody reads the keys, and Ctrl+C has to be a signal.
type consoleTerminal struct {
	keys   *consoleKeys
	stdout io.Writer
	setRaw func() (restore func(), err error)

	once    sync.Once
	restore func() // nil unless the terminal is raw
	err     error  // of setRaw
}

func (t *consoleTerminal) open() error {
	t.once.Do(func() { t.restore, t.err = t.setRaw() })
	return t.err
}

func (t *consoleTerminal) Read(p []byte) (int, error) {
	if err := t.open(); err != nil {
		return 0, err
	}
	return t.keys.Read(p)
}

func (t *consoleTerminal) Write(p []byte) (int, error) {
	if err := t.open(); err != nil {
		return 0, err
	}
	return t.stdout.Write(p)
}

// close makes the terminal as it was, and lets nobody change it any more. The error says why it
// could not become raw.
func (t *consoleTerminal) close() error {
	t.once.Do(func() {})
	if t.restore != nil {
		t.restore()
	}
	return t.err
}

// consoleKeys is what the user types, until Ctrl+].
type consoleKeys struct {
	in   io.Reader
	left chan struct{} // closed after Ctrl+]
	once sync.Once
	end  bool // Ctrl+] was read. What was before it goes out first
}

func (k *consoleKeys) Read(p []byte) (int, error) {
	n := 0
	if !k.end {
		var err error
		n, err = k.in.Read(p)
		i := bytes.IndexByte(p[:n], consoleEscape)
		if i < 0 {
			return n, err
		}
		k.end, n = true, i
	}
	if n == 0 {
		k.once.Do(func() { close(k.left) })
		return 0, io.EOF
	}
	return n, nil
}

// rawTerminal lets each key go through as it is, also Ctrl+C. What is no terminal stays as it is.
func rawTerminal(stdin io.Reader, stdout io.Writer) (restore func(), err error) {
	var undo []func()
	restore = func() {
		for _, f := range undo {
			f()
		}
		undo = nil
	}
	for _, stream := range []struct {
		file   any
		setRaw func(fd uintptr) (*term.State, error)
	}{{stdin, term.SetRawTerminal}, {stdout, term.SetRawTerminalOutput}} {
		fd, isTerminal := term.GetFdInfo(stream.file)
		if !isTerminal {
			continue
		}
		state, err := stream.setRaw(fd)
		if err != nil {
			restore()
			return nil, err
		}
		undo = append(undo, func() { _ = term.RestoreTerminal(fd, state) })
	}
	return restore, nil
}

// allocOfVM returns the allocation with the ID or the prefix of one.
func allocOfVM(client *api.Client, id string) (*api.Allocation, error) {
	if len(id) == 1 {
		return nil, fmt.Errorf("Alloc ID must contain at least two characters")
	}
	found, _, err := client.Allocations().PrefixList(sanitizeUUIDPrefix(id))
	if err != nil {
		return nil, fmt.Errorf("Error querying allocation: %w", err)
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("No allocation(s) with prefix or id %q found", id)
	case 1:
	default:
		return nil, fmt.Errorf("Prefix matched multiple allocations\n\n%s", formatAllocListStubs(found, false, shortId))
	}
	alloc, _, err := client.Allocations().Info(found[0].ID, &api.QueryOptions{Namespace: found[0].Namespace})
	if err != nil {
		return nil, fmt.Errorf("Error querying allocation: %w", err)
	}
	return alloc, nil
}

// lookupVMTask returns the only VM of an allocation, whatever else is in it.
func lookupVMTask(alloc *api.Allocation) (string, error) {
	var vms []string
	if group := alloc.Job.LookupTaskGroup(alloc.TaskGroup); group != nil {
		for _, task := range group.Tasks {
			if task.Driver == "vm" {
				vms = append(vms, task.Name)
			}
		}
	}
	if len(vms) == 1 {
		return vms[0], nil
	}
	return lookupAllocTask(alloc)
}
