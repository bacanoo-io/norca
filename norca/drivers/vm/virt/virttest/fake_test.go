// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

func startVM(t *testing.T, f *Fake, task string) *virt.Spec {
	t.Helper()
	spec := newSpec(task)
	must.NoError(t, f.Define(t.Context(), spec))
	must.NoError(t, f.Start(t.Context(), spec.ID))
	return spec
}

func mustState(t *testing.T, f *Fake, id virt.VMID, exp virt.State) {
	t.Helper()
	got, err := f.State(t.Context(), id)
	must.NoError(t, err)
	must.Eq(t, exp, got)
}

func TestFake_Fail(t *testing.T) {
	f := New()
	spec := newSpec("vm")
	must.NoError(t, f.Define(t.Context(), spec))

	broken := errors.New("broken")
	f.Fail("Start", broken)
	must.ErrorIs(t, f.Start(t.Context(), spec.ID), broken)
	must.ErrorIs(t, f.Start(t.Context(), spec.ID), broken)
	mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseDefined})

	f.Fail("Start", nil)
	must.NoError(t, f.Start(t.Context(), spec.ID))
	mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseRunning})

	f.Fail("State", broken)
	state, err := f.State(t.Context(), spec.ID)
	must.ErrorIs(t, err, broken)
	must.Eq(t, virt.State{}, state)
}

func TestFake_Hang(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New()
		given, waiting := newSpec("given"), newSpec("waiting")
		must.NoError(t, f.Define(t.Context(), given))
		must.NoError(t, f.Define(t.Context(), waiting))
		release := f.Hang("Start")
		more := f.Hang("Start")

		// Only this call hangs, and it ends with its context.
		mustState(t, f, given.ID, virt.State{Phase: virt.PhaseDefined})
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		must.ErrorIs(t, f.Start(ctx, given.ID), context.DeadlineExceeded)

		// The other call waits until every hang is over.
		done := make(chan error, 1)
		go func() { done <- f.Start(t.Context(), waiting.ID) }()
		more()
		more()
		synctest.Wait()
		must.Eq(t, 0, len(done))
		release()
		must.NoError(t, <-done)

		// A call that was given up is never done.
		mustState(t, f, waiting.ID, virt.State{Phase: virt.PhaseRunning})
		mustState(t, f, given.ID, virt.State{Phase: virt.PhaseDefined})
		must.NoError(t, f.Start(t.Context(), given.ID))
	})
}

// TestFake_HangThenDo: the caller gives up, looks and cleans up, and then the
// daemon does what it was asked.
func TestFake_HangThenDo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New()
		spec, waiting := newSpec("vm"), newSpec("waiting")
		must.NoError(t, f.Define(t.Context(), spec))
		must.NoError(t, f.Define(t.Context(), waiting))
		release := f.HangThenDo("Start")

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		must.ErrorIs(t, f.Start(ctx, spec.ID), context.DeadlineExceeded)
		mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseDefined})
		must.NoError(t, f.PowerOff(t.Context(), spec.ID))

		// A call whose context has ended before never comes to the daemon.
		must.ErrorIs(t, f.Start(ctx, waiting.ID), context.DeadlineExceeded)

		release()
		mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseRunning})
		mustState(t, f, waiting.ID, virt.State{Phase: virt.PhaseDefined})

		// It is done once, and new calls do not hang any more.
		must.NoError(t, f.PowerOff(t.Context(), spec.ID))
		release()
		must.False(t, f.Alive(spec.ID))
		must.NoError(t, f.Start(t.Context(), waiting.ID))
	})
}

// TestFake_HangThenDo_Remove: only Remove makes sure that a start that was given
// up does nothing any more.
func TestFake_HangThenDo_Remove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New()
		spec := newSpec("vm")
		must.NoError(t, f.Define(t.Context(), spec))
		release := f.HangThenDo("Start")
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		must.Error(t, f.Start(ctx, spec.ID))
		must.NoError(t, f.Remove(t.Context(), spec.ID))
		release()
		must.False(t, f.Alive(spec.ID))
		must.Nil(t, f.Spec(spec.ID))
	})
}

// TestFake_HangThenDo_Order: what was given up is done in the order of the calls,
// and a call that still waits goes on.
func TestFake_HangThenDo_Order(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New()
		spec := newSpec("vm")
		release := f.HangThenDo("Define")
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		must.Error(t, f.Define(ctx, spec))
		ctx, cancel = context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		second := *spec
		second.VCPUs = 7
		must.Error(t, f.Define(ctx, &second))
		must.Nil(t, f.Spec(spec.ID))

		done := make(chan error, 1)
		go func() { done <- f.Define(t.Context(), newSpec("waiting")) }()
		synctest.Wait()
		release()
		must.NoError(t, <-done)
		must.Eq(t, 7, f.Spec(spec.ID).VCPUs)
		must.NotNil(t, f.Spec(newSpec("waiting").ID))
	})
}

func TestFake_Late(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New()
		spec := newSpec("vm")
		must.NoError(t, f.Define(t.Context(), spec))
		f.Late("Start", time.Minute)
		f.Late("State", time.Second)

		// The answer comes too late, but the host did the work.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute-1)
		defer cancel()
		must.ErrorIs(t, f.Start(ctx, spec.ID), context.DeadlineExceeded)

		begin := time.Now()
		mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseRunning})
		must.Eq(t, time.Second, time.Since(begin))

		f.Late("State", 0)
		begin = time.Now()
		mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseRunning})
		must.Eq(t, 0, time.Since(begin))
	})
}

func TestFake_LoseAndReturn(t *testing.T) {
	f := New()
	ended, stays := startVM(t, f, "ended"), startVM(t, f, "stays")
	events, err := f.Events(t.Context())
	must.NoError(t, err)

	f.Lose()
	_, open := <-events
	must.False(t, open)
	_, err = f.Events(t.Context())
	must.ErrorIs(t, err, errAway)
	_, err = f.List(t.Context())
	must.ErrorIs(t, err, errAway)
	state, err := f.State(t.Context(), ended.ID)
	must.ErrorIs(t, err, errAway)
	must.Eq(t, virt.State{}, state)
	must.ErrorIs(t, f.PowerOff(t.Context(), ended.ID), errAway)

	// Nobody sees why a VM ends while the daemon is away.
	f.End(ended.ID, virt.ReasonShutdown)

	f.Return()
	events, err = f.Events(t.Context())
	must.NoError(t, err)
	mustState(t, f, ended.ID, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonUnknown})
	mustState(t, f, stays.ID, virt.State{Phase: virt.PhaseRunning})

	// The lost event does not come later: the next one is that of the other VM.
	f.End(stays.ID, virt.ReasonCrashed)
	event := <-events
	must.Eq(t, stays.ID, event.ID)
	must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonCrashed}, event.State)
}

func TestFake_Reboot(t *testing.T) {
	f := New()
	ran, off, waits := startVM(t, f, "ran"), startVM(t, f, "off"), newSpec("waits")
	must.NoError(t, f.PowerOff(t.Context(), off.ID))
	must.NoError(t, f.Define(t.Context(), waits))
	console, err := f.OpenConsole(t.Context(), ran.ID)
	must.NoError(t, err)

	f.Reboot()
	mustState(t, f, ran.ID, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonHostRestart})
	mustState(t, f, off.ID, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonHostRestart})
	mustState(t, f, waits.ID, virt.State{Phase: virt.PhaseDefined})
	_, err = console.Read(make([]byte, 1))
	must.ErrorIs(t, err, io.EOF)
}

func TestFake_SetState(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	events, err := f.Events(t.Context())
	must.NoError(t, err)

	noSpace := virt.State{Phase: virt.PhaseNoSpace}
	f.SetState(spec.ID, noSpace)
	mustState(t, f, spec.ID, noSpace)
	must.Eq(t, noSpace, (<-events).State)

	// It stands still, but it did not end.
	must.Error(t, f.Remove(t.Context(), spec.ID))
	must.Error(t, f.Define(t.Context(), spec))
	must.NoError(t, f.PowerOff(t.Context(), spec.ID))
	mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff})
}

// TestFake_SlowReader: nobody reads the events. The VMs go on, and the reader
// can see that events are missing.
func TestFake_SlowReader(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	events, err := f.Events(t.Context())
	must.NoError(t, err)
	for range eventBuffer + 1 {
		f.SetState(spec.ID, virt.State{Phase: virt.PhasePaused})
	}
	for range eventBuffer {
		<-events
	}
	select {
	case _, open := <-events:
		must.False(t, open)
	default:
		t.Fatal("events are missing, and the channel is still open")
	}
}

func TestFake_IgnoreShutdown(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	f.IgnoreShutdown()
	must.NoError(t, f.ShutdownGuest(t.Context(), spec.ID))
	must.NoError(t, f.Shutdown(t.Context(), spec.ID))
	mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseRunning})
	must.NoError(t, f.PowerOff(t.Context(), spec.ID))
	mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff})
}

func TestFake_Calls(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	f.Fail("PowerOff", errors.New("broken"))
	must.Error(t, f.PowerOff(t.Context(), spec.ID))
	must.NoError(t, f.Shutdown(t.Context(), spec.ID))

	must.Eq(t, 1, f.Calls("PowerOff"))
	must.Eq(t, 0, f.Calls("Remove"))
	must.Eq(t, []string{"Define", "Start", "PowerOff", "Shutdown"}, f.History())
}

// TestFake_WrongName: a test with a wrong name would pass and test nothing.
func TestFake_WrongName(t *testing.T) {
	f, d, n := New(), NewDisks(), NewNetwork()
	for name, use := range map[string]func(){
		"fail":    func() { f.Fail("start", nil) },
		"hang":    func() { f.Hang("Boot") },
		"late":    func() { f.Late("Name", time.Second) },
		"calls":   func() { f.Calls("End") },
		"disks":   func() { d.Fail("Start", nil) },
		"network": func() { n.Fail("Clone", nil) },
		"end":     func() { f.End("norca-a-b", virt.ReasonCrashed) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() { must.NotNil(t, recover()) }()
			use()
		})
	}
}

func TestFake_GuestAgent(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	must.NoError(t, f.PingGuest(t.Context(), spec.ID))
	must.NoError(t, f.ShutdownGuest(t.Context(), spec.ID))
	mustState(t, f, spec.ID, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonShutdown})
	must.ErrorContains(t, f.PingGuest(t.Context(), spec.ID), "does not run")

	without := newSpec("without")
	without.GuestAgent = false
	must.NoError(t, f.Define(t.Context(), without))
	must.NoError(t, f.Start(t.Context(), without.ID))
	must.ErrorContains(t, f.PingGuest(t.Context(), without.ID), "no guest agent")
	must.ErrorContains(t, f.ShutdownGuest(t.Context(), without.ID), "no guest agent")
	mustState(t, f, without.ID, virt.State{Phase: virt.PhaseRunning})
}

func TestFake_Console(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	console, err := f.OpenConsole(t.Context(), spec.ID)
	must.NoError(t, err)

	go func() { _, _ = io.WriteString(f.Console(spec.ID), "login:") }()
	text := make([]byte, 6)
	_, err = io.ReadFull(console, text)
	must.NoError(t, err)
	must.Eq(t, "login:", string(text))

	// A second one is refused until the first one is closed.
	_, err = f.OpenConsole(t.Context(), spec.ID)
	must.ErrorContains(t, err, "in use")
	must.NoError(t, console.Close())
	console, err = f.OpenConsole(t.Context(), spec.ID)
	must.NoError(t, err)

	f.End(spec.ID, virt.ReasonCrashed)
	_, err = console.Read(text)
	must.ErrorIs(t, err, io.EOF)
	_, err = f.OpenConsole(t.Context(), spec.ID)
	must.ErrorContains(t, err, "does not run")
}

func TestFake_Usage(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	usage, err := f.Usage(t.Context(), spec.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(spec.MemoryBytes), usage.GuestTotalBytes)
	must.Positive(t, usage.CPUTime)

	f.End(spec.ID, virt.ReasonShutdown)
	_, err = f.Usage(t.Context(), spec.ID)
	must.ErrorContains(t, err, "does not run")
}

func TestFake_SetCPUs(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	must.NoError(t, f.SetCPUs(t.Context(), spec.ID, virt.CPU{Weight: 5, Shared: []int{3}}))
	must.Eq(t, virt.CPU{Weight: 5, Shared: []int{3}}, f.Spec(spec.ID).CPU)
}

func TestFake_SetCapabilities(t *testing.T) {
	f := New()
	got, err := f.Capabilities(t.Context())
	must.NoError(t, err)
	must.True(t, got.Features[virt.FeatureConsole] && got.Features[virt.FeatureGuestAgent] && got.Features[virt.FeatureUEFI])

	f.SetCapabilities(&virt.Capabilities{Problem: "KVM is missing"})
	got, err = f.Capabilities(t.Context())
	must.NoError(t, err)
	must.Eq(t, &virt.Capabilities{Problem: "KVM is missing"}, got)
}

// TestFake_KeepsItsOwnCopy: a test sees what the driver defined, also when the
// driver goes on to use the same Spec.
func TestFake_KeepsItsOwnCopy(t *testing.T) {
	f := New()
	spec := startVM(t, f, "vm")
	must.Eq(t, spec, f.Spec(spec.ID))
	must.Nil(t, f.Spec("norca-a-b"))

	spec.Disks[0].Path = "changed"
	must.Eq(t, "root.disk", f.Spec(spec.ID).Disks[0].Path)
	f.Spec(spec.ID).Options["machine"] = "changed"
	must.Eq(t, "fake-2.0", f.Spec(spec.ID).Options["machine"])
}

// TestCloneSpec_AllFields fills each field, also those that come later, and
// fails if the copy lost one or shares its memory.
func TestCloneSpec_AllFields(t *testing.T) {
	spec := new(virt.Spec)
	fill(t, reflect.ValueOf(spec).Elem())
	got := cloneSpec(spec)
	must.Eq(t, spec, got)
	mustShareNothing(t, "Spec", reflect.ValueOf(spec).Elem(), reflect.ValueOf(got).Elem())
}

func fill(t *testing.T, v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			fill(t, v.Field(i))
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(t, v.Index(0))
	case reflect.Map:
		key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(t, key)
		fill(t, value)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, value)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint64:
		v.SetUint(7)
	default:
		t.Fatalf("a field of the kind %s: add it here and to cloneSpec", v.Kind())
	}
}

func mustShareNothing(t *testing.T, path string, a, b reflect.Value) {
	switch a.Kind() {
	case reflect.Struct:
		for i := range a.NumField() {
			mustShareNothing(t, path+"."+a.Type().Field(i).Name, a.Field(i), b.Field(i))
		}
	case reflect.Slice:
		must.NotEqOp(t, a.Pointer(), b.Pointer(), must.Sprintf("%s has the same memory in the copy", path))
		mustShareNothing(t, path+"[0]", a.Index(0), b.Index(0))
	case reflect.Map:
		must.NotEqOp(t, a.Pointer(), b.Pointer(), must.Sprintf("%s has the same memory in the copy", path))
	}
}
