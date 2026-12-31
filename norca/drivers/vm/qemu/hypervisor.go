// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

// name is the value of "hypervisor" in a job.
const name = "qemu"

// idPrefix is how the ID of each VM starts (virt.NewVMID).
const idPrefix = "norca-"

var (
	_ virt.Hypervisor = (*Hypervisor)(nil)
	_ virt.Meter      = (*Hypervisor)(nil)
	_ virt.Consoler   = (*Hypervisor)(nil)
	_ virt.GuestAgent = (*Hypervisor)(nil)
	_ virt.CPUSetter  = (*Hypervisor)(nil)
	_ virt.OtherNodes = (*Hypervisor)(nil)
)

var (
	errRuns     = errors.New("it runs")
	errNoRun    = errors.New("it does not run")
	errQEMULeft = errors.New("its QEMU is still there")
	errForeign  = errors.New("somebody else has a domain of this name in libvirt: if nobody needs it, turn it off and remove it with virsh undefine --nvram and this name")
)

// Config is what the driver has to say.
type Config struct {
	Socket string // of the libvirt daemon, or empty to look for it
	NodeID string // List returns only the VMs of this node

	// RunDir is for the sockets of the consoles and for what the agent writes down
	// about its VMs. It belongs to this hypervisor alone, is made if it is missing,
	// and may be in memory. With a long path no VM can start: see maxSocketPath.
	RunDir string
}

// Hypervisor runs VMs with QEMU by libvirt.
type Hypervisor struct {
	nodeID    string
	partition string
	log       hclog.Logger
	pool      *pool
	proofs    proofs

	// Tests have a host of their own.
	sys       system
	boot      func() (string, error)
	kernelLog func(func(message string)) error
	lastRun   func(virt.VMID) (string, error)
	free      func(path string) (uint64, error)

	spacePause time.Duration
	cluesLimit time.Duration

	mu       sync.Mutex // also guards the files of proofs
	starting map[virt.VMID]int
	waiting  map[virt.VMID]bool // for space, true if somebody asked since the last look
	readings map[virt.VMID]*reading
	logLooks map[virt.VMID]chan struct{} // closed when the look at the log ends
	warned   bool
}

// New does not need libvirt yet. While it is away, all calls return an error.
func New(cfg Config, log hclog.Logger) (*Hypervisor, error) {
	if cfg.NodeID == "" || cfg.RunDir == "" {
		return nil, errors.New("the hypervisor needs the ID of the node and a directory")
	}
	p := newPool("", poolSize, log)
	p.dial = func(ctx context.Context) (net.Conn, error) {
		// The daemon can be installed or changed while the agent runs.
		socket, err := findSocket(cfg.Socket)
		if err != nil {
			return nil, err
		}
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	sys := system{root: "/"}
	return &Hypervisor{
		nodeID: cfg.NodeID, partition: partition, log: log, pool: p, proofs: proofs{cfg.RunDir},
		sys: sys, boot: sys.bootID, kernelLog: kernelLog, lastRun: sys.lastRun, free: freeBytes,
		spacePause: spacePause,
		cluesLimit: cluesLimit,
		starting:   map[virt.VMID]int{},
		waiting:    map[virt.VMID]bool{},
		readings:   map[virt.VMID]*reading{},
		logLooks:   map[virt.VMID]chan struct{}{},
	}, nil
}

// Close ends all calls and connections. The VMs go on.
func (h *Hypervisor) Close() { h.pool.close() }

func (h *Hypervisor) Name() string { return name }

func (h *Hypervisor) facts(ctx context.Context) (*hostFacts, error) {
	var a *hostAnswers
	err := h.pool.call(ctx, func(l *golibvirt.Libvirt) (err error) {
		a, err = askHost(l)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("asking libvirt about the host: %w", err)
	}
	return readHost(a, h.sys)
}

func (h *Hypervisor) Capabilities(ctx context.Context) (*virt.Capabilities, error) {
	facts, err := h.facts(ctx)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.warned && h.sys.read("/proc/sys/fs/protected_hardlinks") == "0" {
		h.warned = true
		h.log.Warn("users of this host can make hard links to files of others: set the sysctl fs.protected_hardlinks to 1")
	}
	return facts.publish(), nil
}

// Group is the group of QEMU. A file that QEMU reads and does not own, as an
// image or the seed disk, needs it.
func (h *Hypervisor) Group(ctx context.Context) (int, error) {
	facts, err := h.facts(ctx)
	if err != nil {
		return 0, err
	}
	if facts.group < 0 {
		return 0, errors.New("libvirt does not say which group QEMU has")
	}
	return facts.group, nil
}

func (h *Hypervisor) Define(ctx context.Context, vm *virt.Spec) error {
	facts, err := h.facts(ctx)
	if err != nil {
		return err
	}
	if facts.problem != "" {
		return errors.New(facts.problem)
	}
	boot, err := h.boot()
	if err != nil {
		return err
	}
	for _, disk := range vm.Disks {
		if err := checkDisk(disk, diskHead(disk.Path)); err != nil {
			return err
		}
	}
	def := definition{uuid: uuid.Generate(), boot: boot, partition: h.partition, console: h.proofs.console(vm.ID)}
	// A mistake in the spec is found before the VM is touched.
	if _, err := domainXML(vm, facts, &def); err != nil {
		return err
	}

	refused := make(chan error, 1) // why libvirt was not asked for more
	err = h.pool.call(ctx, func(l *golibvirt.Libvirt) error {
		def := def
		_, a, err := ask(l, vm.ID)
		if err != nil && !golibvirt.IsNotFound(err) {
			return err
		}
		if a != nil {
			if h.isForeign(vm.ID, a) {
				refused <- errForeign
				return nil
			}
			if !a.off() {
				refused <- errRuns
				return nil
			}
			def.uuid = a.uuid // libvirt gives each name only one
		}
		text, err := domainXML(vm, facts, &def)
		if err != nil {
			refused <- err
			return nil
		}
		// Written first. After a crash between the two, a VM that never started must
		// not have the end of the definition before it.
		before, err := h.replaceProof(vm.ID, &proof{UUID: def.uuid, Owner: vm.Owner, Boot: boot})
		if err != nil {
			refused <- err
			return nil
		}
		if _, err = l.DomainDefineXMLFlags(string(text), golibvirt.DomainDefineValidate); err != nil && isAnswer(err) {
			h.restoreProof(vm.ID, before)
		}
		return err
	})
	return named("defining", vm.ID, orRefused(err, refused))
}

// orRefused returns the error that a function for the pool could not return,
// because the pool takes each error that is not from libvirt for a broken
// connection.
func orRefused(err error, refused <-chan error) error {
	if err != nil {
		return err
	}
	select {
	case err := <-refused:
		return err
	default:
		return nil
	}
}

// diskHead returns enough of a file for checkDisk, or nil.
func diskHead(path string) []byte {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	head, _ := io.ReadAll(io.LimitReader(file, 4096))
	return head
}

// replaceProof returns what was there before. It refuses a VM whose QEMU lives.
func (h *Hypervisor) replaceProof(id virt.VMID, next *proof) (*proof, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	before, err := h.proofs.load(id)
	if err != nil {
		h.log.Warn("what was written down about a VM cannot be read", "vm", id, "error", err)
	}
	if err := h.sys.gone(id, before); err != nil {
		return nil, err
	}
	return before, h.proofs.store(id, next)
}

func (h *Hypervisor) restoreProof(id virt.VMID, before *proof) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var err error
	if before == nil {
		err = h.proofs.remove(id)
	} else {
		err = h.proofs.store(id, before)
	}
	h.warn(id, err)
}

// change changes what is written down about a VM, if there is something.
func (h *Hypervisor) change(id virt.VMID, f func(p *proof)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.changeLocked(id, f)
}

// known returns what is written down about a VM, and if a call of this agent starts it now.
func (h *Hypervisor) known(id virt.VMID) (p *proof, isStarting bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, err = h.proofs.load(id)
	return p, h.starting[id] > 0, err
}

// note writes down what was found out about the run of p. The files of the host are read
// without h.mu, because one that hangs would stop the calls for all VMs. So a start can
// have come meanwhile. Then nothing is written, and same is false: what was found out can be
// about the wrong run. f can see that another call was faster and wrote the end down.
func (h *Hypervisor) note(id virt.VMID, p *proof, f func(now *proof)) (same bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now, _ := h.proofs.load(id)
	if h.starting[id] > 0 || !sameRun(p, now) {
		return false
	}
	if p == nil {
		return true
	}
	if now.LogBefore != p.LogBefore || p.Ended && !now.Ended {
		return false
	}
	was := *now
	if f(now); *now != was {
		h.warn(id, h.proofs.store(id, now))
	}
	return true
}

func (h *Hypervisor) changeLocked(id virt.VMID, f func(p *proof)) error {
	p, err := h.proofs.load(id)
	if p == nil {
		return err
	}
	before := *p
	if f(p); *p == before {
		return nil
	}
	return h.proofs.store(id, p)
}

func (h *Hypervisor) Start(ctx context.Context, id virt.VMID) error {
	boot, err := h.boot()
	if err != nil {
		return err
	}
	if err := h.sys.makePartition(h.partition); err != nil {
		return err
	}
	h.mu.Lock()
	h.starting[id]++
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.starting[id]--; h.starting[id] == 0 {
			delete(h.starting, id)
		}
	}()

	refused := make(chan error, 1)
	asked := make(chan struct{}, 1)
	// Without it, what the log says about an earlier run could be taken for the end of this
	// one. So the VM does not start then.
	earlier, err := h.logOf(ctx, id)
	if err != nil {
		return named("starting", id, err)
	}
	logBefore := runMark(earlier)
	err = h.pool.start(ctx, func(l *golibvirt.Libvirt) error {
		dom, a, err := ask(l, id)
		if err != nil {
			return err
		}
		if h.isForeign(id, a) {
			refused <- errForeign
			return nil
		}
		if !a.off() {
			refused <- errRuns
			return nil
		}
		next := &proof{UUID: a.uuid, Boot: boot, Started: true, LogBefore: logBefore}
		if a.meta != nil {
			next.Owner = a.meta.Owner
		}
		// The connection is there. Without the mark, a VM that ended soon after its
		// start would look as if it never started.
		if _, err := h.replaceProof(id, next); err != nil {
			refused <- err
			return nil
		}
		asked <- struct{}{}
		return l.DomainCreate(dom)
	})
	if err == nil {
		if err = orRefused(nil, refused); err != nil {
			return named("starting", id, err)
		}
		pid, pidStart, _ := h.sys.qemu(id)
		if pid == 0 {
			pid = pidUnseen
		}
		daemon := h.sys.daemon()
		h.warn(id, h.change(id, func(p *proof) { p.PID, p.PIDStart, p.Daemon = pid, pidStart, daemon }))
		return nil // State looks for the number again
	}
	// After an answer the function has ended, and the VM does not run.
	if isAnswer(err) && len(asked) > 0 {
		if run, unread := h.logOf(ctx, id); unread == nil && runMark(run) != logBefore {
			err = withLog(err, run)
		}
		left := h.sys.waitGone(ctx, id, nil)
		if left == nil {
			left = h.change(id, func(p *proof) { p.Ended, p.Reason = true, virt.ReasonFailed })
		}
		err = errors.Join(err, left)
	}
	return named("starting", id, err)
}

func (h *Hypervisor) Shutdown(ctx context.Context, id virt.VMID) error {
	find := h.finder(id)
	return named("shutting down", id, h.pool.shutdown(ctx, id, func(l *golibvirt.Libvirt) error {
		dom, err := find(l)
		if err != nil {
			return err
		}
		return unlessOff(l, dom, l.DomainShutdownFlags(dom, golibvirt.DomainShutdownAcpiPowerBtn))
	}))
}

// unlessOff drops an error that only says that the VM does not run.
func unlessOff(l *golibvirt.Libvirt, dom golibvirt.Domain, err error) error {
	if !hasCode(err, golibvirt.ErrOperationInvalid) {
		return err
	}
	state, _, now := l.DomainGetState(dom, 0)
	if now == nil && golibvirt.DomainState(state) == golibvirt.DomainShutoff || golibvirt.IsNotFound(now) {
		return nil
	}
	return err
}

// isOn asks if there is something to turn off, with a usual place. a is nil if libvirt does
// not know the VM.
func (h *Hypervisor) isOn(ctx context.Context, id virt.VMID) (_ *answer, on bool, _ error) {
	var a *answer
	err := h.pool.call(ctx, func(l *golibvirt.Libvirt) (err error) {
		_, a, err = ask(l, id)
		return err
	})
	switch {
	case golibvirt.IsNotFound(err):
		h.pool.hasEnded(id)
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case h.isForeign(id, a):
		return nil, false, errForeign
	case !a.off():
		return a, true, nil
	}
	h.pool.hasEnded(id)
	return a, false, nil
}

func (h *Hypervisor) PowerOff(ctx context.Context, id virt.VMID) error {
	_, on, err := h.isOn(ctx, id)
	if err != nil {
		return named("turning off", id, err)
	}
	done := make(chan struct{}, 1)
	if on {
		refused := make(chan error, 1)
		err := h.pool.powerOff(ctx, id, func(l *golibvirt.Libvirt) error {
			dom, a, err := ask(l, id)
			if err != nil {
				return err
			}
			if h.isForeign(id, a) {
				refused <- errForeign
				return nil
			}
			if err = l.DomainDestroyFlags(dom, 0); err == nil {
				done <- struct{}{}
			}
			return unlessOff(l, dom, err)
		})
		if err = orRefused(err, refused); err != nil && !golibvirt.IsNotFound(err) {
			return named("turning off", id, err)
		}
	}
	h.mu.Lock()
	p, _ := h.proofs.load(id)
	h.mu.Unlock()
	if err := h.sys.waitGone(ctx, id, p); err != nil {
		return named("turning off", id, err)
	}
	if len(done) == 0 {
		return nil // it had ended before, and State finds out why
	}
	h.warn(id, h.change(id, func(p *proof) {
		if p.Started && !p.Ended {
			p.Ended, p.Reason = true, virt.ReasonPowerOff
		}
	}))
	return nil
}

// undefineAll also deletes what libvirt keeps beside the definition: a saved
// state, snapshots, checkpoints and the variables of UEFI.
const undefineAll = golibvirt.DomainUndefineManagedSave | golibvirt.DomainUndefineSnapshotsMetadata |
	golibvirt.DomainUndefineNvram | golibvirt.DomainUndefineCheckpointsMetadata

func (h *Hypervisor) Remove(ctx context.Context, id virt.VMID) error {
	a, on, err := h.isOn(ctx, id)
	if err == nil && on {
		err = errRuns
	}
	if err == nil && a != nil {
		err = h.undefine(ctx, id)
	}
	if err != nil {
		return named("removing", id, err)
	}

	h.mu.Lock()
	p, _ := h.proofs.load(id)
	h.mu.Unlock()
	if err := h.sys.waitGone(ctx, id, p); err != nil {
		return named("removing", id, err)
	}
	if p != nil {
		err = h.sys.removeAppArmor(p.UUID)
	}
	if a != nil {
		err = errors.Join(err, h.sys.removeAppArmor(a.uuid))
	}
	// The reason of the end is partly in the log.
	if state, same, wrong := h.find(ctx, id, a, p); same && wrong == nil {
		h.tellEnd(id, p, state)
	}
	if err := h.sys.removeLogs(id); err != nil {
		h.log.Warn("the log of a VM that is gone is left", "vm", id, "error", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.readings[id]; r != nil && isClosed(r.done) {
		delete(h.readings, id)
	}
	return named("removing", id, errors.Join(err, h.proofs.remove(id)))
}

// undefine takes the definition of a VM away until libvirt does not know the VM any more. A
// start that was given up can run at any moment before that. Then the VM has to be turned
// off, also if it goes on without a definition.
func (h *Hypervisor) undefine(ctx context.Context, id virt.VMID) error {
	refused := make(chan error, 1)
	runs := make(chan struct{}, 1)
	try := func(l *golibvirt.Libvirt, turnOff bool) error {
		for {
			dom, a, err := ask(l, id)
			switch {
			case golibvirt.IsNotFound(err):
				return nil
			case err != nil:
				return err
			case h.isForeign(id, a):
				refused <- errForeign
				return nil
			case a.off():
				err = l.DomainUndefineFlags(dom, undefineAll)
				if hasCode(err, golibvirt.ErrOperationInvalid) {
					err = nil // it can run now
				}
			case turnOff:
				err = unlessOff(l, dom, l.DomainDestroyFlags(dom, 0))
			default:
				runs <- struct{}{}
				return nil
			}
			if err != nil && !golibvirt.IsNotFound(err) {
				return err
			}
		}
	}
	err := h.pool.undefine(ctx, func(l *golibvirt.Libvirt) error { return try(l, false) })
	if err == nil && len(runs) > 0 {
		err = h.pool.powerOff(ctx, id, func(l *golibvirt.Libvirt) error { return try(l, true) })
	}
	return orRefused(err, refused)
}

// isForeign says that a domain with the name of a VM does not belong to Norca. One
// that was edited by hand can have lost the element of Norca.
func (h *Hypervisor) isForeign(id virt.VMID, a *answer) bool {
	if a.ours {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	p, _ := h.proofs.load(id)
	return p == nil || p.UUID != a.uuid
}

// logPause is how long the last words of a QEMU can be on their way to its log.
const logPause = 200 * time.Millisecond

func (h *Hypervisor) State(ctx context.Context, id virt.VMID) (virt.State, error) {
	waited := false
	for range 3 {
		h.mu.Lock()
		before, _ := h.proofs.load(id)
		h.mu.Unlock()

		var a *answer
		err := h.pool.call(ctx, func(l *golibvirt.Libvirt) (err error) {
			_, a, err = ask(l, id)
			return err
		})
		if err != nil {
			a = nil
			if ctx.Err() != nil {
				return virt.State{}, named("reading the state of", id, err)
			}
		}
		state, same, wrong := h.find(ctx, id, a, before)
		switch {
		case wrong != nil:
			return virt.State{}, named("reading the state of", id, wrong)
		case !same:
			continue // it was started or defined meanwhile, so the answer is an old one
		case golibvirt.IsNotFound(err):
			pid, err := h.living(id)
			if pid == 0 && err == nil {
				err = virt.ErrNotFound
			}
			return virt.State{}, err
		case state.Phase == virt.PhaseUnknown:
			return state, named("reading the state of", id, err)
		case err != nil && state.Phase == virt.PhaseEnded && state.Reason == virt.ReasonUnknown && !waited:
			// The driver takes the first end for the last word. So this one is only for
			// a VM whose end neither libvirt nor the log explains.
			waited = true
			select {
			case <-time.After(logPause):
			case <-ctx.Done():
			}
			continue
		}
		return state, nil
	}
	return virt.State{}, nil
}

// living returns the QEMU of a VM without a question to libvirt, or 0.
func (h *Hypervisor) living(id virt.VMID) (int, error) {
	p, _, _ := h.known(id)
	return h.sys.living(id, p)
}

// find puts together the answer of libvirt and what the host says, and writes
// down what is new. same is false if the VM was started or defined again after
// before was read, so that the answer can be older than that. With an error the
// state is unknown.
func (h *Hypervisor) find(ctx context.Context, id virt.VMID, a *answer, before *proof) (state virt.State, same bool, err error) {
	boot, err := h.boot()
	if err != nil {
		return virt.State{}, true, err
	}
	p, isStarting, err := h.known(id)
	if err != nil {
		// Without the proof an end cannot be told from a VM that waits for its start.
		h.log.Warn("what was written down about a VM cannot be read", "vm", id, "error", err)
	}
	if !sameRun(before, p) {
		return virt.State{}, false, nil
	}
	pid, unread := h.sys.living(id, p)
	state, lost := judge(a, evidence{boot: boot, proof: p, alive: pid > 0 || unread != nil, starting: isStarting})
	switch state.Phase {
	case virt.PhaseRunning, virt.PhasePaused, virt.PhaseNoSpace:
		if p != nil {
			// It ends the VM when the guest shuts down, and can be gone before anybody asks.
			p.Daemon = cmp.Or(h.sys.daemon(), p.Daemon)
			if !h.note(id, p, func(now *proof) { now.Daemon = p.Daemon }) {
				return virt.State{}, false, nil
			}
		}
		if unread == nil && pid == 0 {
			if pid, _, err = h.sys.byName(id); err != nil {
				return virt.State{}, true, err
			}
		}
		if unread == nil && pid == 0 {
			// It ended after this answer, or while the daemon was away. Then a new daemon
			// says once more that it runs before it looks.
			return virt.State{}, false, nil
		}
		if p == nil || !p.Ended && (p.PID == pid || unread != nil) {
			break
		}
		if unread != nil {
			return virt.State{}, true, unread
		}
		// A start that was given up, or one that somebody else made.
		if start, alive, err := h.sys.process(pid); err == nil && alive {
			next := proof{UUID: a.uuid, Owner: p.Owner, Boot: boot, Started: true, PID: pid, PIDStart: start, Daemon: p.Daemon}
			if !h.note(id, p, func(now *proof) { *now = next }) {
				return virt.State{}, false, nil
			}
		}
	case virt.PhaseUnknown:
		return state, true, unread
	}
	if state.Phase == virt.PhaseNoSpace {
		h.mu.Lock()
		h.awaitSpace(id)
		h.mu.Unlock()
	}
	if !lost {
		return state, true, nil
	}
	reason := golibvirt.DomainShutoffUnknown
	if a != nil && (p == nil || p.PID != 0) {
		// Before that, it is the reason of an earlier run.
		reason = golibvirt.DomainShutoffReason(a.reason)
	}
	c, err := h.clues(ctx, id, p)
	if err != nil {
		return virt.State{}, true, err
	}
	if c.said == golibvirt.DomainShutoffShutdown && (p == nil || a != nil && a.uuid != p.UUID) {
		// The log can be of an earlier VM, so it does not say alone that all went well.
		c.said = golibvirt.DomainShutoffUnknown
	}
	if a == nil && c.byDaemon && c.said == golibvirt.DomainShutoffUnknown {
		// The daemon is there again and ends the QEMU of a guest that shut down or was
		// turned off. It says which of them in a moment.
		return virt.State{}, true, nil
	}
	state.Reason = endReason(reason, c)
	if !h.note(id, p, func(now *proof) {
		switch {
		case now.Ended && !p.Ended && (a == nil || a.uuid == p.UUID):
			state.Reason = now.Reason
		case a != nil && p.PID != 0:
			now.Ended, now.Reason = true, state.Reason
		}
	}) {
		return virt.State{}, false, nil
	}
	return state, true, nil
}

func (h *Hypervisor) warn(id virt.VMID, err error) {
	if err != nil {
		h.log.Warn("the state of a VM could not be written down", "vm", id, "error", err)
	}
}

func sameRun(a, b *proof) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UUID == b.UUID && a.Owner == b.Owner && a.Boot == b.Boot && a.Started == b.Started && a.PID == b.PID && a.PIDStart == b.PIDStart
}

// cluesLimit is how long a question waits for the files that say why a VM ended.
const cluesLimit = 5 * time.Second

var errSlowClues = errors.New("the VM ended, and the logs of the host that can say why do not answer")

// reading is one look at these files. It can hang with them.
type reading struct {
	p     proof // of the run that it is about, empty if there is none
	done  chan struct{}
	clues clues // after done
	late  bool  // somebody waited for it in vain. Guarded by h.mu
}

// patience ends when a question about several VMs has waited long enough for these files,
// for all of them together. If a look hangs already, the files of the other VMs most likely
// hang too, and nobody waits.
func (h *Hypervisor) patience(ctx context.Context) (context.Context, context.CancelFunc) {
	limit := h.cluesLimit
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.readings {
		if r.late && !isClosed(r.done) {
			limit = 0
		}
	}
	return context.WithTimeoutCause(ctx, limit, errSlowClues)
}

// clues looks why the QEMU of a VM ended. After the limit nobody guesses: the error says
// that the reason is not known yet. The look goes on, and its result is for the next
// question about the same run. So the list and the events of all VMs do not hang with the
// files of one, and there is one look at a time for each VM.
func (h *Hypervisor) clues(ctx context.Context, id virt.VMID, p *proof) (clues, error) {
	var about proof
	if p != nil {
		about = *p
	}
	h.mu.Lock()
	r := h.readings[id]
	if r != nil && isClosed(r.done) && (p == nil || r.p != about) {
		r = nil // it is about another run, or nobody can say about which
	}
	if r == nil {
		r = &reading{p: about, done: make(chan struct{})}
		h.readings[id] = r
		go func() {
			defer close(r.done)
			var of *proof
			if p != nil {
				of = &about
			}
			r.clues = h.sys.lastEnd(id, of)
			if about.PID > 0 {
				r.clues.forMemory = killedForMemory(about.PID, h.kernelLog)
			}
		}()
	}
	late := r.late
	h.mu.Unlock()

	ctx, cancel := context.WithTimeoutCause(ctx, h.cluesLimit, errSlowClues)
	defer cancel()
	if !late {
		select {
		case <-r.done:
		case <-ctx.Done():
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !isClosed(r.done) {
		r.late = true
		return clues{}, cmp.Or(context.Cause(ctx), errSlowClues)
	}
	if h.readings[id] == r {
		delete(h.readings, id)
	}
	if r.p != about || late && p == nil {
		return clues{}, errSlowClues // the next question looks at the files of this run
	}
	return r.clues, nil
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func (h *Hypervisor) List(ctx context.Context) ([]virt.Info, error) {
	all, err := h.look(ctx)
	if err != nil {
		return nil, err
	}
	patient, cancel := h.patience(ctx)
	defer cancel()
	var infos []virt.Info
	for id, a := range all.answers {
		if a.meta.Owner.NodeID != h.nodeID {
			continue
		}
		state, same, err := h.find(patient, id, a, all.before[id])
		if err != nil && ctx.Err() != nil {
			return nil, fmt.Errorf("listing the VMs: %w", ctx.Err())
		}
		if err != nil {
			h.log.Warn("the state of a VM cannot be read", "vm", id, "error", err)
		}
		if err != nil || !same {
			state = virt.State{}
		}
		infos = append(infos, virt.Info{ID: id, Owner: a.meta.Owner, State: state})
	}
	for _, vm := range all.lost {
		if vm.Owner.NodeID == h.nodeID {
			infos = append(infos, vm)
		}
	}
	return infos, nil
}

// ListOthers only looks. The client that made these VMs may still be there.
func (h *Hypervisor) ListOthers(ctx context.Context) ([]virt.Info, error) {
	boot, err := h.boot()
	if err != nil {
		return nil, err
	}
	all, err := h.look(ctx)
	if err != nil {
		return nil, err
	}
	var infos []virt.Info
	for id, a := range all.answers {
		if a.meta.Owner.NodeID == h.nodeID {
			continue
		}
		pid, _, err := h.sys.qemu(id)
		state, _ := judge(a, evidence{boot: boot, alive: pid > 0 || err != nil})
		infos = append(infos, virt.Info{ID: id, Owner: a.meta.Owner, State: state})
	}
	for _, vm := range all.lost {
		if vm.Owner.NodeID != h.nodeID {
			infos = append(infos, vm)
		}
	}
	return infos, nil
}

// allVMs are the VMs that Norca made on this host, of all node IDs.
type allVMs struct {
	answers map[virt.VMID]*answer // each has its owner
	before  map[virt.VMID]*proof  // what was written down before libvirt was asked
	lost    []virt.Info           // libvirt does not know them any more, and their QEMU lives or can live
}

// look finds all VMs or returns an error: the caller may remove what belongs to
// a VM that is not there. The limits of the pool hold for it.
func (h *Hypervisor) look(ctx context.Context) (*allVMs, error) {
	all := &allVMs{before: map[virt.VMID]*proof{}}
	h.mu.Lock()
	ids, err := h.proofs.all()
	for _, id := range ids {
		all.before[id], _ = h.proofs.load(id)
	}
	h.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("listing the VMs: %w", err)
	}

	answers, err := h.domains(ctx)
	if err != nil {
		return nil, err
	}
	// The directory of the agent can be lost too.
	written, err := h.sys.written()
	if err != nil {
		return nil, fmt.Errorf("listing the VMs: %w", err)
	}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(append(written, ids...)))) {
		if answers[id] != nil {
			continue
		}
		// It can be a VM that started just now.
		p, _, unread := h.known(id)
		left := h.sys.gone(id, p)
		if left == nil {
			continue
		}
		if p == nil {
			p = all.before[id]
		}
		if p == nil {
			return nil, fmt.Errorf("listing the VMs: it cannot be read to whom %s belongs: %w", id, errors.Join(unread, left))
		}
		all.lost = append(all.lost, virt.Info{ID: id, Owner: p.Owner})
	}
	maps.DeleteFunc(answers, func(_ virt.VMID, a *answer) bool { return !a.ours })
	all.answers = answers
	return all, nil
}

// domains returns all domains with a name of Norca.
func (h *Hypervisor) domains(ctx context.Context) (map[virt.VMID]*answer, error) {
	var answers map[virt.VMID]*answer
	err := h.pool.call(ctx, func(l *golibvirt.Libvirt) error {
		found := map[virt.VMID]*answer{}
		domains, _, err := l.ConnectListAllDomains(1, 0)
		if err != nil {
			return err
		}
		for _, dom := range domains {
			if !strings.HasPrefix(dom.Name, idPrefix) {
				continue
			}
			a, err := describe(l, dom)
			if golibvirt.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			found[virt.VMID(dom.Name)] = a
		}
		answers = found
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing the VMs: %w", err)
	}

	for id, a := range answers {
		if a.ours && a.meta == nil {
			return nil, fmt.Errorf("listing the VMs: it cannot be read to whom %s belongs", id)
		}
	}
	return answers, nil
}

// maxEvents is how many events wait for a reader before the channel is closed.
const maxEvents = 1024

func (h *Hypervisor) Events(ctx context.Context) (<-chan virt.Event, error) {
	raw, cancel := context.WithCancel(ctx)
	in := h.pool.events(raw)
	timeout := time.NewTimer(h.pool.limit)
	defer timeout.Stop()
	select {
	case e, open := <-in:
		if open && e.connected {
			break
		}
		cancel()
		if err := h.pool.usable(ctx); err != nil {
			return nil, err
		}
		return nil, errors.New("the connection for the events ended")
	case <-timeout.C:
		cancel()
		return nil, errors.New("libvirt cannot be reached for its events")
	}

	out := make(chan virt.Event, maxEvents)
	go func() {
		defer cancel()
		defer close(out)
		for e := range in {
			if e.connected || e.lost {
				return
			}
			event, ok := h.translate(ctx, e)
			if !ok {
				continue
			}
			select {
			case out <- event:
			default:
				return // nobody reads
			}
		}
	}()
	return out, nil
}

// translate makes an event for the driver. It never asks libvirt, so one VM
// cannot hold up the events of the others. If it is not sure what an event
// means, it sends PhaseUnknown, and the reader asks for the state.
func (h *Hypervisor) translate(ctx context.Context, e rawEvent) (virt.Event, bool) {
	if !strings.HasPrefix(e.dom.Name, idPrefix) {
		return virt.Event{}, false
	}
	event := virt.Event{ID: virt.VMID(e.dom.Name), At: time.Now()}
	switch golibvirt.DomainEventType(e.event) {
	case golibvirt.DomainEventStarted, golibvirt.DomainEventResumed:
		event.State.Phase = virt.PhaseRunning
	case golibvirt.DomainEventSuspended:
		event.State.Phase = virt.PhasePaused
		if golibvirt.DomainEventSuspendedDetailType(e.detail) == golibvirt.DomainEventSuspendedIoerror {
			event.State.Phase = virt.PhaseNoSpace
			h.mu.Lock()
			h.awaitSpace(event.ID)
			h.mu.Unlock()
		}
	case golibvirt.DomainEventPmsuspended:
		event.State.Phase = virt.PhasePaused
	case golibvirt.DomainEventStopped:
		event.State = h.stopped(ctx, event.ID, uuidOf(e.dom), golibvirt.DomainEventStoppedDetailType(e.detail))
	default:
		return virt.Event{}, false
	}
	return event, true
}

// stopped returns the end that an event means. It is unknown while the VM lives,
// because the event can be about an earlier run.
func (h *Hypervisor) stopped(ctx context.Context, id virt.VMID, uuid string, detail golibvirt.DomainEventStoppedDetailType) virt.State {
	p, isStarting, _ := h.known(id)
	if p == nil || p.UUID != uuid || !p.Started || isStarting || h.sys.gone(id, p) != nil {
		return virt.State{}
	}
	reason := p.Reason
	if !p.Ended {
		patient, cancel := h.patience(ctx)
		c, err := h.clues(patient, id, p)
		cancel()
		if err != nil {
			return virt.State{} // the reader asks for the state
		}
		reason = endReason(stoppedReasons[detail], c)
		if !h.note(id, p, func(now *proof) {
			if now.Ended {
				reason = now.Reason
			}
			now.Ended, now.Reason = true, reason
		}) {
			return virt.State{}
		}
	}
	return virt.State{Phase: virt.PhaseEnded, Reason: reason}
}
