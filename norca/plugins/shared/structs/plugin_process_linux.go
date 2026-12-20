// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package structs

import (
	"fmt"
	"os"
	"strconv"
)

// processStartStamp returns the start time of the process in clock ticks
// since boot (field 22 of /proc/<pid>/stat). It does not depend on the wall
// clock, which can be set while a plugin runs.
func processStartStamp(pid int) (uint64, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	return parseProcStatStart(raw)
}

// parseProcStatStart reads the start time from the content of a
// /proc/<pid>/stat file. The command name (field 2) is in parentheses and may
// hold spaces and parentheses itself, so the fields are counted from the last
// closing parenthesis.
func parseProcStatStart(raw []byte) (uint64, error) {
	end := -1
	for i := len(raw) - 1; i >= 0; i-- {
		if raw[i] == ')' {
			end = i
			break
		}
	}
	if end < 0 {
		return 0, fmt.Errorf("no command name in the process stat")
	}

	// fields after the command name, the first of them is field 3 (state)
	const startField = 22
	field := 2
	for i := end + 1; i < len(raw); {
		for i < len(raw) && raw[i] == ' ' {
			i++
		}
		j := i
		for j < len(raw) && raw[j] != ' ' && raw[j] != '\n' {
			j++
		}
		if j == i {
			break
		}
		field++
		if field == startField {
			return strconv.ParseUint(string(raw[i:j]), 10, 64)
		}
		i = j
	}
	return 0, fmt.Errorf("the process stat has %d fields, the start time is field %d", field, startField)
}
