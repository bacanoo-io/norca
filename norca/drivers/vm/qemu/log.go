// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

const (
	qemuStarted = " starting up libvirt version"
	qemuEnded   = ": shutting down, reason="

	maxLogTail = 64 << 10 // is read
	// What goes on to the log of the agent, with an end for each line.
	maxLogLines = 20
	maxLogText  = 4 << 10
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
	path := s.logPath(id, ".log")
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	if info, err := file.Stat(); err == nil && info.Size() > maxLogTail {
		_, _ = file.Seek(-maxLogTail, io.SeekEnd)
	}
	tail, _ := io.ReadAll(io.LimitReader(file, maxLogTail))
	text := string(tail)
	start := strings.LastIndex(text, qemuStarted)
	if start < 0 {
		return text
	}
	return text[strings.LastIndexByte(text[:start], '\n')+1:]
}

// lastLines returns the last lines that QEMU and libvirt wrote in a run. Something
// that the guest did can be in them, so nothing stays that changes a terminal.
func lastLines(run string) []string {
	lines := strings.Split(run, "\n")
	if strings.Contains(lines[0], qemuStarted) {
		lines = lines[1:]
		// The command that starts QEMU comes first, and each of its lines but the last
		// has a mark at the end.
		if end := slices.IndexFunc(lines, func(line string) bool { return !strings.HasSuffix(line, ` \`) }); end > 0 {
			lines = lines[end+1:]
		}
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
// say it. before is the last run before this start.
func withLog(err error, before, now string) error {
	first := func(run string) string { line, _, _ := strings.Cut(run, "\n"); return line }
	if first(before) == first(now) {
		return err // it failed before there was a QEMU
	}
	said := err.Error()
	more := slices.DeleteFunc(lastLines(now), func(line string) bool {
		return strings.Contains(said, line) || strings.Contains(line, qemuEnded)
	})
	if len(more) == 0 {
		return err
	}
	return fmt.Errorf("%w (the log of QEMU: %s)", err, strings.Join(more, "; "))
}

// tellEnd writes the last lines of a VM to the log of the agent, if it did not end
// well. After that the log can go.
func (h *Hypervisor) tellEnd(id virt.VMID, state virt.State) {
	switch state.Phase {
	case virt.PhaseEnded:
		if state.Reason != virt.ReasonCrashed && state.Reason != virt.ReasonFailed && state.Reason != virt.ReasonUnknown {
			return
		}
	case virt.PhaseUnknown:
	default:
		return
	}
	if lines := lastLines(h.sys.lastRun(id)); len(lines) > 0 {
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
