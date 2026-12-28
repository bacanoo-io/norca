// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package users

import (
	"errors"
	"os/user"
	"slices"
	"strconv"
	"strings"
)

// SplitSpec returns the user and the group in the user of a task, "user" or "user:group". The
// drivers do not look at what follows a second colon, so it is dropped here too.
func SplitSpec(spec string) (name, group string) {
	name, rest, _ := strings.Cut(spec, ":")
	group, _, _ = strings.Cut(rest, ":")
	return name, group
}

// IsRootUser returns whether the user of a SplitSpec is root, by the name or the ID. Without a
// name the drivers take root.
func IsRootUser(name string) bool {
	id, err := strconv.Atoi(name)
	return name == "" || name == "root" || err == nil && id == 0
}

// InRootGroup returns whether the node gives a user, by its name or ID, the group with the ID
// 0, as the main one or another. The error is ErrUnknown when the node does not have the user.
func InRootGroup(name string) (bool, error) {
	lock.Lock()
	defer lock.Unlock()
	return inRootGroup(name, user.Lookup, user.LookupId, (*user.User).GroupIds)
}

func inRootGroup(name string, lookup, lookupID func(string) (*user.User, error),
	groups func(*user.User) ([]string, error)) (bool, error) {
	if id, err := strconv.Atoi(name); err == nil {
		name, lookup = strconv.Itoa(id), lookupID // the drivers never take a number for a name
	}
	u, err := lookup(name)
	_, noName := errors.AsType[user.UnknownUserError](err)
	_, noID := errors.AsType[user.UnknownUserIdError](err)
	if noName || noID {
		return false, ErrUnknown
	}
	if err != nil {
		return false, err
	}
	ids, err := groups(u)
	return u.Gid == "0" || slices.Contains(ids, "0"), err
}

// ErrUnknown says that the node does not have a user.
var ErrUnknown = errors.New("unknown user")

// NeedsGroup returns whether the user of a task is an ID without a group. For an ID that is in
// no passwd file, the drivers take the group with the ID 0. A node with Windows has no such IDs:
// the caller asks for that, as a server does not know where the task will run.
func NeedsGroup(spec string) bool {
	name, group := SplitSpec(spec)
	_, err := strconv.Atoi(name)
	return err == nil && !IsRootUser(name) && group == ""
}

// IsRootGroup returns whether a job that names this group, by its name or ID, gets the group
// with the ID 0 on this node.
func IsRootGroup(group string) bool {
	return isRootGroup(group, func(name string) (*user.Group, error) {
		lock.Lock()
		defer lock.Unlock()
		return user.LookupGroup(name)
	})
}

func isRootGroup(group string, lookup func(string) (*user.Group, error)) bool {
	if group == "" {
		return false
	}
	// The drivers never take a number for a name.
	if id, err := strconv.Atoi(group); err == nil {
		return id == 0
	}
	if group == "root" {
		return true // also on a node that cannot look it up
	}
	g, err := lookup(group)
	return err == nil && g.Gid == "0"
}
