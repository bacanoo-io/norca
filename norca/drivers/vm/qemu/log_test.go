// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

const logDir = "/var/log/libvirt/qemu/"

// newRun is how libvirt begins the log of each run.
const newRun = `2026-01-02 03:04:05.678+0000: starting up libvirt version: 9.0.0, package: 9.0.0-4, hostname: h
LC_ALL=C \
HOME=/var/lib/libvirt/qemu/domain-1-web \
/usr/bin/qemu-system-x86_64 \
-name guest=web,debug-threads=on \
-msg timestamp=on
`

func TestLastLines(t *testing.T) {
	many := func(n, size int) (lines []string) {
		for i := range n {
			lines = append(lines, fmt.Sprintf("%0*d", size, i))
		}
		return lines
	}
	text := func(lines []string) string { return strings.Join(lines, "\n") + "\n" }
	for name, tc := range map[string]struct {
		log string
		exp []string
	}{
		"empty":                {"", nil},
		"only the command":     {newRun, nil},
		"after the command":    {newRun + "one\n\n  two \n", []string{"one", "two"}},
		"the last run":         {newRun + "old\n" + newRun + "new\n", []string{"new"}},
		"no command":           {"2026-01-02 03:04:05.678+0000: starting up libvirt version: 9\none\n", []string{"one"}},
		"not ended yet":        {newRun + "one\ntwo", []string{"one", "two"}},
		"many lines":           {newRun + text(many(30, 3)), many(30, 3)[10:]},
		"many bytes":           {newRun + text(many(10, 1000)), many(10, 1000)[6:]},
		"a run that is longer": {newRun + text(many(maxLogTail/10, 10)), many(maxLogTail/10, 10)[maxLogTail/10-20:]},
		"cut in the command":   {newRun[strings.Index(newRun, "/usr/bin"):] + "one\n", []string{"one"}},
		"words in a line":      {newRun + "one\nx" + newRun[:30] + "libvirt version: 9\n", []string{"one", "x" + newRun[:30] + "libvirt version: 9"}},
		"one long line":        {newRun + "short\n" + strings.Repeat("x", 9000) + "\n", []string{strings.Repeat("x", maxLogText-1)}},
		"control characters": {
			newRun + "a\x1b[31mb\tc\rd\x00\xffe\u202eé\n",
			[]string{`a\x1b[31mb\tc\rd\x00\xffe\u202eé`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			f.write(logDir+"norca-a-web.log", tc.log)
			run, err := h.sys.lastRun("norca-a-web")
			must.NoError(t, err)
			lines := lastLines(run)
			must.Eq(t, tc.exp, lines)
			must.LessEq(t, maxLogText, len(text(lines)))
		})
	}
}

func TestLastRun_OnlyFiles(t *testing.T) {
	f, h, _ := testHypervisor(t)
	run, err := h.sys.lastRun("norca-a-web")
	must.NoError(t, err)
	must.Eq(t, "", run, must.Sprint("no file"))
	// It is there, or can be, and cannot be read.
	_, err = h.sys.lastRun("norca-\x00")
	must.Error(t, err)
	if openPlain == 0 {
		t.Skip("links are refused only on Linux")
	}
	f.write("/secret", "secret\n")
	if err := os.Symlink(filepath.Join(f.root, "secret"), filepath.Join(f.root, "norca-a-web.log")); err != nil {
		t.Skip("no right to make a link here")
	}
	f.write(logDir+"x", "")
	must.NoError(t, os.Rename(filepath.Join(f.root, "norca-a-web.log"), filepath.Join(f.root, logDir, "norca-a-web.log")))
	run, err = h.sys.lastRun("norca-a-web")
	must.Error(t, err)
	must.Eq(t, "", run)
	must.NoError(t, h.sys.removeLogs("norca-a-web"))
	must.True(t, h.sys.has("/secret"))
	must.False(t, h.sys.has(logDir+"norca-a-web.log"))
}

// TestRemove_Log: libvirt never removes the log of a VM. What it says about a bad end
// goes to the log of the agent before.
func TestRemove_Log(t *testing.T) {
	var runDir string // of the present VM
	for name, tc := range map[string]struct {
		end  func(f *fakeHost, d *fakeDomain)
		seen string // the reason in the log of the agent, or empty
	}{
		"crashed": {func(f *fakeHost, d *fakeDomain) {
			f.end(d, golibvirt.DomainShutoffCrashed, golibvirt.DomainEventStoppedFailed)
		}, "crashed"},
		"unknown": {func(f *fakeHost, d *fakeDomain) { f.end(d, golibvirt.DomainShutoffUnknown, 0) }, "unknown"},
		"lost": {func(f *fakeHost, d *fakeDomain) {
			f.gone(d)
			delete(f.domains, d.dom.Name)
		}, "unknown"},
		"lost with its record": {func(f *fakeHost, d *fakeDomain) {
			f.gone(d)
			delete(f.domains, d.dom.Name)
			must.NoError(f.t, os.RemoveAll(runDir))
		}, "unknown"},
		"shutdown": {func(f *fakeHost, d *fakeDomain) {
			f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
		}, ""},
		"turned off": {func(f *fakeHost, d *fakeDomain) {
			f.end(d, golibvirt.DomainShutoffDestroyed, golibvirt.DomainEventStoppedDestroyed)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, dir := testHypervisor(t)
			runDir = dir
			var out bytes.Buffer
			h.log = hclog.New(&hclog.LoggerOptions{Output: &out})
			s, id := startVM(t, h)
			f.appendLog(id, "qemu: it is broken\x1b[0m\n")
			kept := []string{id + ".log.3", id + "x.log", id + ".logs", "norca.log"}
			for _, name := range append(kept, id+".log.0", id+".log.1", id+".log.2") {
				f.write(logDir+name, "")
			}
			must.ErrorIs(t, h.Remove(t.Context(), s.ID), errRuns)
			must.True(t, h.sys.has(logDir+id+".log"))
			f.on(id, func(d *fakeDomain) { tc.end(f, d) })
			must.NoError(t, h.Remove(t.Context(), s.ID))

			if tc.seen == "" {
				must.Eq(t, "", out.String())
			} else {
				for _, exp := range []string{id, "reason=" + tc.seen, `qemu: it is broken\x1b[0m`} {
					must.StrContains(t, out.String(), exp)
				}
			}
			entries, err := os.ReadDir(filepath.Join(f.root, logDir))
			must.NoError(t, err)
			var left []string
			for _, e := range entries {
				left = append(left, e.Name())
			}
			must.SliceContainsAll(t, kept, left)
			out.Reset()
			must.NoError(t, h.Remove(t.Context(), s.ID))
			must.Eq(t, "", out.String(), must.Sprint("once is enough"))
		})
	}
}

// TestRemove_LogOfNoRun: a VM that never ran has nothing to say.
func TestRemove_LogOfNoRun(t *testing.T) {
	f, h, _ := testHypervisor(t)
	var out bytes.Buffer
	h.log = hclog.New(&hclog.LoggerOptions{Output: &out})
	s := testSpec(t)
	must.NoError(t, h.Define(t.Context(), s))
	f.appendLog(string(s.ID), "2026-01-02 03:04:05.678+0000: starting up libvirt version: 9\nold\n")
	must.NoError(t, h.Remove(t.Context(), s.ID))
	must.Eq(t, "", out.String())
	must.False(t, h.sys.has(logDir+string(s.ID)+".log"))
}

// TestRemove_LogStays: a log that cannot be deleted does not keep the VM, and the next
// one with this name does not take its reason.
func TestRemove_LogStays(t *testing.T) {
	f, h, _ := testHypervisor(t)
	var out bytes.Buffer
	h.log = hclog.New(&hclog.LoggerOptions{Output: &out})
	s, id := startVM(t, h)
	f.write(logDir+id+".log.0/x", "")
	f.appendLog(id, "qemu: the first run\n"+said("shutdown"))
	keep, err := os.ReadFile(h.sys.logPath(s.ID, ".log"))
	must.NoError(t, err)
	f.on(id, func(d *fakeDomain) { f.end(d, golibvirt.DomainShutoffShutdown, 0) })
	must.NoError(t, h.Remove(t.Context(), s.ID))
	must.StrContains(t, out.String(), id+".log.0")
	f.write(logDir+id+".log", string(keep))
	out.Reset()

	must.NoError(t, h.Define(t.Context(), s))
	release := f.hang(proc(callCreate))
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	must.ErrorIs(t, h.Start(ctx, s.ID), errMaybeDone)
	mustEnd(t, h, s.ID, virt.ReasonUnknown)
	must.NoError(t, h.Remove(t.Context(), s.ID))
	must.StrNotContains(t, out.String(), "the first run")
}

// TestRemoveLogs_OnlyNorca: an ID that is no name of a file never gets into a path.
func TestRemoveLogs_OnlyNorca(t *testing.T) {
	f, h, _ := testHypervisor(t)
	f.write(logDir+"web.log", "")
	f.write(logDir+"norca-a/x", "")
	for _, id := range []virt.VMID{"web", "norca-a/../web", `norca-a\..\web`, ""} {
		must.NoError(t, h.sys.removeLogs(id))
	}
	must.True(t, h.sys.has(logDir+"web.log"))
}

// TestStart_FailedSaysWhy: the error of a start has what QEMU wrote, once.
func TestStart_FailedSaysWhy(t *testing.T) {
	const inError = "qemu: this is in the error"
	for name, tc := range map[string]struct {
		log string // of this start
		exp string
	}{
		"more in the log": {
			newRun + inError + "\nqemu: only in the log\n2026-01-02 03:04:06.000+0000: shutting down, reason=failed\n",
			"internal error: " + inError + " (the log of QEMU: qemu: only in the log)",
		},
		"all in the error": {newRun + inError + "\n", "internal error: " + inError},
		"no QEMU started":  {"", "internal error: " + inError},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			s := testSpec(t)
			must.NoError(t, h.Define(t.Context(), s))
			f.appendLog(string(s.ID), "2025-01-02 03:04:05.678+0000: starting up libvirt version: 9.0.0\nqemu: the run before\n")
			real := f.daemon.host
			f.daemon.host = func(proc uint32, args []byte) ([]byte, *golibvirt.Error) {
				if proc != callCreate {
					return real(proc, args)
				}
				f.appendLog(string(s.ID), tc.log)
				return nil, &golibvirt.Error{Code: uint32(golibvirt.ErrInternalError), Message: "internal error: " + inError}
			}
			err := h.Start(t.Context(), s.ID)
			must.ErrorContains(t, err, tc.exp)
			must.True(t, strings.HasSuffix(err.Error(), tc.exp), must.Sprint(err))
			must.True(t, hasCode(err, golibvirt.ErrInternalError))
			must.False(t, errors.Is(err, errQEMULeft))
		})
	}
}
