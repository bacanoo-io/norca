// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/store"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// handleVersion is that of handleState.
const handleVersion = 1

// handleState is what the client stores of a task. It stores it once, after the start.
type handleState struct {
	VMID      virt.VMID
	StartedAt time.Time
	Agent     bool // the guest has an agent, and is ready when that answers
	Disk      store.RootDisk

	// ConsoleLog says if the output of the console goes to the log of the task.
	ConsoleLog bool

	// Connection is a virt.Connection as JSON. It is what takes the card away again.
	Connection []byte
}

// task is one start of a task. Its VM has the same ID as that of the start before, which
// is gone then.
type task struct {
	cfg  *drivers.TaskConfig
	vm   handleState
	card *virt.Connection

	// cpu is what the VM was started with, or nil if an agent before this one started it.
	cpu *virt.CPU

	// poke has a value when somebody thinks that the state of the VM is another one now.
	poke chan struct{}
	done chan struct{} // closed when exit is set

	console *console
	logged  chan struct{} // closed when nothing more gets into the log

	mu    sync.Mutex
	state virt.State // the last one that was seen. Unknown is no end
	ready bool       // the guest agent has answered once
	seen  virt.Reason
	fault string // why the task has failed, however its VM ends
	exit  *drivers.ExitResult
	ended time.Time
	// replaced is set when the VM with this ID belongs to a later start.
	replaced bool
	order    *stopOrder // nil until the VM has to end
}

func newTask(cfg *drivers.TaskConfig, vm handleState, card *virt.Connection) *task {
	return &task{cfg: cfg, vm: vm, card: card, poke: make(chan struct{}, 1), done: make(chan struct{}),
		console: newConsole(vm.ConsoleLog && cfg.StdoutPath != ""), logged: make(chan struct{})}
}

// look lets follow ask for the state of the VM soon.
func (t *task) look() {
	select {
	case t.poke <- struct{}{}:
	default:
	}
}

func (t *task) hasEnded() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

func (t *task) lastState() virt.State {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

// isOver says if a VM that was started cannot write any more. A VM that is only defined,
// or that is not there, was changed by somebody else: it ran before.
func isOver(state virt.State, err error) bool {
	if err != nil {
		return errors.Is(err, virt.ErrNotFound)
	}
	return state.Phase == virt.PhaseEnded || state.Phase == virt.PhaseDefined
}

// saw takes what the host says about the VM of a task. It returns a text for the user if
// something happened that is no end.
func (t *task) saw(state virt.State, err error) (news string) {
	if isOver(state, err) {
		reason := virt.ReasonUnknown
		if err == nil && state.Phase == virt.PhaseEnded {
			reason = state.Reason
		}
		t.finish(reason)
		return ""
	}
	if err != nil {
		state = virt.State{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exit != nil {
		return "" // the VM with this ID can be that of the next start
	}
	before := t.state.Phase
	if state.Phase == virt.PhaseUnknown {
		// What the user was told last still holds.
		if before != virt.PhaseNoSpace && before != virt.PhasePaused {
			t.state = state
		}
		return ""
	}
	t.state = state
	switch {
	case state.Phase == before:
		return ""
	case state.Phase == virt.PhaseNoSpace:
		return "The VM stands still: the pool of its disk has no space. It goes on when there is space again"
	case state.Phase == virt.PhasePaused:
		return "The VM stands still: somebody paused it on the host"
	case before == virt.PhaseNoSpace || before == virt.PhasePaused:
		return "The VM goes on"
	}
	return ""
}

// finish ends the task. Only the first call counts.
func (t *task) finish(reason virt.Reason) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exit != nil {
		return
	}
	if reason == virt.ReasonUnknown {
		reason = t.seen
	}
	t.state = virt.State{Phase: virt.PhaseEnded, Reason: reason}
	t.exit = exitOf(reason)
	if t.fault != "" {
		t.exit = &drivers.ExitResult{ExitCode: 1, Err: errors.New(t.fault)}
	}
	t.ended = time.Now()
	close(t.done)
}

// fail lets the task fail, however its VM ends.
func (t *task) fail(why string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fault = why
}

func exitOf(reason virt.Reason) *drivers.ExitResult {
	failed := func(text string) *drivers.ExitResult { return &drivers.ExitResult{ExitCode: 1, Err: errors.New(text)} }
	switch reason {
	case virt.ReasonShutdown:
		return &drivers.ExitResult{}
	case virt.ReasonPowerOff:
		return failed("the VM was turned off")
	case virt.ReasonCrashed:
		return failed("the guest crashed")
	case virt.ReasonOutOfMemory:
		exit := failed("the VM was over its limit of memory on the host")
		exit.OOMKilled = true
		return exit
	case virt.ReasonFailed:
		return failed("the hypervisor could not go on with the VM")
	case virt.ReasonHostRestart:
		return failed("the host was started again, and the VM was not")
	default:
		return failed("the VM ended, and nobody saw why")
	}
}

// taskOf returns a task, or an error that the client knows.
func (d *Driver) taskOf(id string) (*task, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t := d.tasks[id]; t != nil {
		return t, nil
	}
	return nil, drivers.ErrTaskNotFound
}

// allTasks returns the tasks that have not ended.
func (d *Driver) allTasks() []*task {
	d.mu.Lock()
	defer d.mu.Unlock()
	var all []*task
	for _, t := range d.tasks {
		if !t.hasEnded() {
			all = append(all, t)
		}
	}
	return all
}

// add takes a task over, and looks after it from now on.
func (d *Driver) add(t *task) {
	d.mu.Lock()
	d.tasks[t.cfg.ID] = t
	d.mu.Unlock()
	t.look()
	d.work.Go(func() { d.follow(t) })
	d.work.Go(func() { d.serveConsole(t) })
}

// follow looks after one VM until it ends. All that it asks the host is one call after
// the other, so that a guest that hangs holds up only itself.
func (d *Driver) follow(t *task) {
	select {
	case <-d.hostOpen:
	case <-t.done:
		return
	case <-d.ctx.Done():
		return
	}
	d.mu.Lock()
	host := d.host
	d.mu.Unlock()

	if t.cpu == nil && d.wasReady(host, t) {
		t.setReady()
	}
	isServed, isNoted, cpu := t.cpu != nil, false, t.cpu
	var cardAgain, cpuAgain time.Time
	// Others can have the lock at each tick, for example one that tries every second too. So what
	// was left out gets its turn when the lock is free.
	var free <-chan struct{}
	ifFree := func(f func()) bool {
		isDone, held := d.ifCurrentNow(t, f)
		if held != nil {
			free = held
		}
		return isDone
	}
	tick := time.NewTicker(d.times.look)
	defer tick.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-t.done:
			return
		case <-t.poke:
			d.check(host, t)
			continue
		case <-tick.C:
		case <-free:
		}
		free = nil
		if !isServed && !time.Now().Before(cardAgain) {
			var err error
			if ifFree(func() { err = d.resume(host, t) }) {
				isServed = d.isServed(t, err)
				cardAgain = time.Now().Add(d.times.again)
			}
		}
		if free == nil { // a guest that hangs would make this miss its turn
			d.askReady(host, t)
		}
		if !isNoted && t.isReady() {
			isNoted = ifFree(func() { d.noteReady(host, t) })
		}
		now, isKnown := d.cpuOf(t.cfg)
		if !isKnown || cpu != nil && slices.Equal(now.Shared, cpu.Shared) || time.Now().Before(cpuAgain) || t.lastState().Phase == virt.PhaseUnknown {
			continue
		}
		var err error
		if !ifFree(func() { err = d.setCPUs(host, t, now) }) {
			continue
		}
		if err != nil {
			d.log.Warn("cannot set the cores of a VM, trying again", "vm", t.vm.VMID, "error", err)
			cpuAgain = time.Now().Add(d.times.again)
			continue
		}
		cpu = &now
	}
}

// check asks for the state of the VM.
func (d *Driver) check(host *Host, t *task) {
	ctx, cancel := context.WithTimeout(d.ctx, d.times.call)
	defer cancel()
	state, err := host.Hypervisor.State(ctx, t.vm.VMID)
	if d.ctx.Err() != nil {
		return
	}
	if news := t.saw(state, err); news != "" {
		d.tell(t.cfg, news)
	}
}

// resume lets the network serve the card again.
func (d *Driver) resume(host *Host, t *task) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.times.call)
	defer cancel()
	return host.Network.Resume(ctx, t.card)
}

// isServed looks at what resume returned. It returns true if there is no more to do.
func (d *Driver) isServed(t *task, err error) bool {
	switch {
	case err == nil:
		return true
	case !errors.Is(err, virt.ErrCardGone):
		d.log.Warn("the network of a VM is not served yet", "vm", t.vm.VMID, "error", err)
		return false
	case t.lastState().Phase == virt.PhaseUnknown:
		return false // after a restart of the host the VM is gone too, and that is the reason
	}
	// This guest never gets a network again, and a new start does. So the task fails, and
	// its restart block decides.
	const why = "the network of the VM is gone"
	t.fail(why)
	d.log.Error(why, "vm", t.vm.VMID, "error", err)
	d.tell(t.cfg, "The network of the VM is gone, so the VM is shut down")
	d.orderStop(t, d.times.clean, false)
	return true
}

// askReady asks the guest agent until it has answered once.
func (d *Driver) askReady(host *Host, t *task) {
	agent, ok := host.Hypervisor.(virt.GuestAgent)
	t.mu.Lock()
	isAsked := ok && t.vm.Agent && !t.ready && t.state.Phase == virt.PhaseRunning
	t.mu.Unlock()
	if !isAsked {
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.times.agent)
	defer cancel()
	if agent.PingGuest(ctx, t.vm.VMID) != nil {
		return
	}
	t.setReady()
}

// noteReady writes a file for the next agent: the client stores its handle only once, right
// after the start.
func (d *Driver) noteReady(host *Host, t *task) {
	if err := writeFile(readyPath(host, t), []byte(t.cfg.ID)); err != nil {
		d.log.Warn("cannot write down that a guest is ready", "vm", t.vm.VMID, "error", err)
	}
}

// setReady takes the answer of the guest. If the task has ended since it was asked, it can be
// that of the next start. A task that has not ended still has its VM.
func (t *task) setReady() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ready = t.ready || t.exit == nil
}

func (t *task) isReady() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ready
}

// setCPUs gives the VM the cores that it can use now.
func (d *Driver) setCPUs(host *Host, t *task, cpu virt.CPU) error {
	setter, ok := host.Hypervisor.(virt.CPUSetter)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.times.call)
	defer cancel()
	return setter.SetCPUs(ctx, t.vm.VMID, cpu)
}

// TaskReady says if the guest is ready, from what the driver knows.
func (d *Driver) TaskReady(id string) (bool, error) {
	t, err := d.taskOf(id)
	if err != nil {
		return false, err
	}
	if !t.vm.Agent {
		return true, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.ready:
		return true, nil
	case t.exit != nil:
		return false, errors.New("the VM has ended")
	case t.state.Phase == virt.PhaseUnknown:
		return false, errors.New("the hypervisor does not say how the VM is")
	default:
		return false, errors.New("the guest agent has not answered yet")
	}
}

// WaitTask sends the end of the task. While nobody knows how the VM is, it has not ended. The
// last output of the console gets a short time to come into the log: after the end the client
// closes that.
func (d *Driver) WaitTask(ctx context.Context, id string) (<-chan *drivers.ExitResult, error) {
	t, err := d.taskOf(id)
	if err != nil {
		return nil, err
	}
	result := make(chan *drivers.ExitResult, 1)
	go func() {
		defer close(result)
		select {
		case <-t.done:
			select {
			case <-t.logged:
			case <-time.After(d.times.output):
			case <-ctx.Done():
			}
			result <- t.exit.Copy()
		case <-ctx.Done():
			result <- &drivers.ExitResult{Err: ctx.Err()}
		}
	}()
	return result, nil
}

// InspectTask says what the driver knows about a task.
func (d *Driver) InspectTask(id string) (*drivers.TaskStatus, error) {
	t, err := d.taskOf(id)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	status := &drivers.TaskStatus{
		ID: id, Name: t.cfg.Name, State: drivers.TaskStateRunning,
		StartedAt: t.vm.StartedAt, CompletedAt: t.ended, ExitResult: t.exit.Copy(),
		DriverAttributes: map[string]string{"vm": string(t.vm.VMID), "state": t.state.Phase.String()},
	}
	switch t.state.Phase {
	case virt.PhaseEnded:
		status.State = drivers.TaskStateExited
	case virt.PhaseUnknown:
		status.State = drivers.TaskStateUnknown
	}
	return status, nil
}

// RecoverTask takes over a VM that an agent before this one started. It asks nobody: the
// client restores one task after the other, and starts a task again that it cannot
// recover. Until the hypervisor answers, the state is unknown.
func (d *Driver) RecoverTask(handle *drivers.TaskHandle) error {
	if handle == nil || handle.Config == nil {
		return errors.New("there is no handle")
	}
	if handle.Version != handleVersion {
		return fmt.Errorf("the handle has the unknown version %d", handle.Version)
	}
	if !d.isOn() {
		return errors.New("the VM driver is not enabled on this node")
	}
	if _, err := d.taskOf(handle.Config.ID); err == nil {
		return nil
	}
	var vm handleState
	if err := handle.GetDriverState(&vm); err != nil {
		return fmt.Errorf("the handle cannot be read: %w", err)
	}
	var card virt.Connection
	if err := json.Unmarshal(vm.Connection, &card); err != nil {
		return fmt.Errorf("the handle has no network card: %w", err)
	}
	d.add(newTask(handle.Config.Copy(), vm, &card))
	return nil
}

// wasReady reads what askReady wrote down.
func (d *Driver) wasReady(host *Host, t *task) bool {
	start, err := os.ReadFile(readyPath(host, t))
	return err == nil && string(start) == t.cfg.ID
}

// allocDir has the files of the VMs of an allocation. Everybody can pass it, but not list
// it: the user of the VMs has to reach a seed disk.
func allocDir(host *Host, allocID string) string { return filepath.Join(host.RunDir, allocID) }

// filesOf returns all that the driver writes for one VM.
func filesOf(host *Host, allocID string, id virt.VMID) []string {
	path := filepath.Join(allocDir(host, allocID), string(id))
	files := make([]string, len(fileEnds))
	for i, end := range fileEnds {
		files[i] = path + end
	}
	return files
}

var fileEnds = []string{".seed", ".ready", ".ready.tmp"}

func readyPath(host *Host, t *task) string {
	return filepath.Join(allocDir(host, t.cfg.AllocID), string(t.vm.VMID)+".ready")
}

func seedPath(host *Host, allocID string, id virt.VMID) string {
	return filepath.Join(allocDir(host, allocID), string(id)+".seed")
}

// createIn makes a file that only the agent can read, and its directory. Another VM of the
// allocation can take the directory away at any time.
func (d *Driver) createIn(dir, name string) (*os.File, error) {
	d.dirs.Lock()
	defer d.dirs.Unlock()
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o711); err != nil { // whatever the umask is
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// removeDir removes the directory of an allocation, if no VM has a file in it.
func (d *Driver) removeDir(dir string) {
	d.dirs.Lock()
	defer d.dirs.Unlock()
	_ = os.Remove(dir)
}

// writeFile writes a small file, or leaves the old one.
func writeFile(path string, data []byte) error {
	next := path + ".tmp"
	if err := os.WriteFile(next, data, 0o600); err != nil {
		return err
	}
	return os.Rename(next, path)
}
