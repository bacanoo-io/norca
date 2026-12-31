// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

const (
	// So much of each part is read. virtlogd begins a new part after 2 MiB. With less, the
	// line with the signal that ended QEMU could be missed.
	maxLogTail = 2 << 20
	// What goes on to the log of the agent, with an end for each line.
	maxLogLines = 20
	maxLogText  = 4 << 10
)

// libvirt writes these lines before and after each run, with its own time. The same
// words in a line of QEMU mean nothing.
const logTime = `(?m)^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}\+0000: `

var (
	runStarted = regexp.MustCompile(logTime + `starting up libvirt version: `)
	runEnded   = regexp.MustCompile(logTime + `shutting down, reason=([a-z]+)$`)
)

// logEnds are the ends of the names that virtlogd gives to a log and to the older
// parts of it.
var logEnds = []string{".log", ".log.0", ".log.1", ".log.2"}

func (s system) logPath(id virt.VMID, end string) string {
	return s.path("/var/log/libvirt/qemu/" + string(id) + end)
}

// lastRun returns what the log of a VM has about its last run. The first line
// has the time of the start.
func (s system) lastRun(id virt.VMID) string {
	run := s.readLog(id, ".log")
	if runStarted.MatchString(run) {
		return run
	}
	// The log went on in a new file in the middle of this run, unless the older one has
	// the end of its run already.
	if older := s.readLog(id, ".log.0"); run == "" || !runEnded.MatchString(older) {
		return older + run
	}
	return run
}

// readLog returns the end of one part of a log, from the last start of a run on if there
// is one.
func (s system) readLog(id virt.VMID, end string) string {
	file, err := os.OpenFile(s.logPath(id, end), os.O_RDONLY|openPlain, 0)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	if info.Size() > maxLogTail {
		_, _ = file.Seek(-maxLogTail, io.SeekEnd)
	}
	tail, _ := io.ReadAll(io.LimitReader(file, maxLogTail))
	text := string(tail)
	if starts := runStarted.FindAllStringIndex(text, -1); len(starts) > 0 {
		return text[starts[len(starts)-1][0]:]
	}
	return text
}

// runMark tells a run from the one before it, by the time in its first line.
func runMark(run string) string {
	if run == "" {
		return ""
	}
	line, _, _ := strings.Cut(run, "\n")
	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:8])
}

// runOf returns what the log has about the run that p is about. It is empty if that
// one never got as far as QEMU, and the log still ends with an earlier run.
func (s system) runOf(id virt.VMID, p *proof) string {
	run := s.lastRun(id)
	if p != nil && p.LogBefore == runMark(run) {
		return ""
	}
	return run
}

// lastLines returns the last lines that QEMU and libvirt wrote in a run. Something
// that the guest did can be in them, so nothing stays that changes a terminal.
func lastLines(run string) []string {
	lines := strings.Split(run, "\n")
	if runStarted.MatchString(lines[0]) {
		lines = lines[1:]
	}
	// The command that starts QEMU comes first, and each of its lines but the last has
	// a mark at the end. The log can begin in the middle of it.
	if end := slices.IndexFunc(lines, func(line string) bool { return !strings.HasSuffix(line, ` \`) }); end > 0 {
		lines = lines[end+1:]
	}
	var last []string
	size := 0
	for _, line := range slices.Backward(lines) {
		line = escaped(strings.TrimSpace(line))
		if line == "" {
			continue
		}
		if len(last) == 0 && len(line) >= maxLogText {
			line = strings.ToValidUTF8(line[:maxLogText-1], "")
		}
		if size += len(line) + 1; size > maxLogText || len(last) == maxLogLines {
			break
		}
		last = append(last, line)
	}
	slices.Reverse(last)
	return last
}

// escaped writes each character that cannot be printed as Go does it.
func escaped(line string) string {
	var out strings.Builder
	for len(line) > 0 {
		r, size := utf8.DecodeRuneInString(line)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&out, `\x%02x`, line[0])
		case unicode.IsPrint(r):
			out.WriteRune(r)
		default:
			quoted := strconv.QuoteRune(r)
			out.WriteString(quoted[1 : len(quoted)-1])
		}
		line = line[size:]
	}
	return out.String()
}

// withLog adds to the error of a start what QEMU wrote, as far as libvirt did not
// say it. The run is empty if the start failed before there was a QEMU.
func withLog(err error, run string) error {
	said := err.Error()
	more := slices.DeleteFunc(lastLines(run), func(line string) bool {
		return strings.Contains(said, line) || runEnded.MatchString(line)
	})
	if len(more) == 0 {
		return err
	}
	return fmt.Errorf("%w (the log of QEMU: %s)", err, strings.Join(more, "; "))
}

// tellEnd writes the last lines of a VM to the log of the agent, if it did not end
// well. After that the log can go.
func (h *Hypervisor) tellEnd(id virt.VMID, p *proof, state virt.State) {
	switch state.Phase {
	case virt.PhaseEnded:
		if state.Reason != virt.ReasonCrashed && state.Reason != virt.ReasonFailed && state.Reason != virt.ReasonUnknown {
			return
		}
	case virt.PhaseUnknown:
	default:
		return
	}
	if lines := lastLines(h.sys.runOf(id, p)); len(lines) > 0 {
		h.log.Warn("a VM did not end well, and these are the last lines of QEMU", "vm", id, "reason", state.Reason, "lines", strings.Join(lines, "\n"))
	}
}

// removeLogs deletes the log of a VM, which libvirt keeps for ever. A link is
// deleted itself, and not what it points to.
func (s system) removeLogs(id virt.VMID) error {
	if !strings.HasPrefix(string(id), idPrefix) || strings.ContainsAny(string(id), `/\`) {
		return nil
	}
	var err error
	for _, end := range logEnds {
		err = errors.Join(err, removeFile(s.logPath(id, end)))
	}
	return err
}
