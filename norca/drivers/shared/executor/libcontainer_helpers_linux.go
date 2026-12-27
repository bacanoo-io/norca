// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/users"
	"github.com/moby/sys/user"
	"github.com/opencontainers/runc/libcontainer"
	"golang.org/x/sys/unix"
)

// setProcessUser resolves userSpec ("", "user", "uid", "user:group",
// "uid:gid", ...) against the /etc/passwd and /etc/group files that the
// command sees and sets the numeric credentials on process.
//
// Older libcontainer releases accepted the user as a string and resolved it
// inside the container during init; libcontainer now takes numeric IDs, so the
// lookup happens here with the same defaults (uid 0, gid 0) and the same
// supplementary group semantics (the groups listing the user as a member).
func setProcessUser(process *libcontainer.Process, command *ExecCommand, userSpec string) error {
	passwdPath, err := chrootFile(command, "/etc/passwd")
	if err != nil {
		return fmt.Errorf("failed to resolve passwd file in %s: %w", command.TaskDir, err)
	}
	groupPath, err := chrootFile(command, "/etc/group")
	if err != nil {
		return fmt.Errorf("failed to resolve group file in %s: %w", command.TaskDir, err)
	}

	defaults := &user.ExecUser{Uid: 0, Gid: 0, Home: "/"}
	execUser, err := user.GetExecUserPath(userSpec, defaults, passwdPath, groupPath)
	if err != nil {
		return fmt.Errorf("failed to look up user %q: %w", userSpec, err)
	}

	// The files can be of the job, where the chroot does not have those of the host. Root and
	// its group are refused by name and ID before the start, so another name must not lead to
	// them.
	name, group := users.SplitSpec(userSpec)
	if execUser.Uid == 0 && !users.IsRootUser(name) {
		return fmt.Errorf("user %q has the ID of root in the passwd file of the task", userSpec)
	}
	if execUser.Uid != 0 && execUser.Gid == 0 && group != "" && !users.IsRootGroup(group) {
		return fmt.Errorf("group %q has the ID of root in the group file of the task", group)
	}
	entries, err := user.ParsePasswdFileFilter(passwdPath, func(u user.User) bool { return u.Uid == execUser.Uid })
	if err != nil {
		entries = nil // no passwd file
	}
	if execUser.Uid != 0 && group == "" && (execUser.Gid == 0 || slices.Contains(execUser.Sgids, 0)) {
		// A user that the node gives this group keeps it. One in no file has it too, which
		// the client has refused already, unless it allows root.
		if in, err := users.InRootGroup(name); !in && (!errors.Is(err, users.ErrUnknown) || len(entries) > 0) {
			return fmt.Errorf("user %q would have the group of root, which it does not have on this node: the passwd and group files "+
				"of the task say so, or have no entry for it; name the group too, as in \"1234:1234\"", userSpec)
		}
	}

	process.UID = execUser.Uid
	process.GID = execUser.Gid
	process.AdditionalGroups = execUser.Sgids

	// The environment of the task came from the agent, which runs as
	// another user: USER, LOGNAME and HOME named that user.
	if userSpec != "" {
		if len(entries) > 0 {
			name = entries[0].Name
		}
		process.Env = withUserEnv(process.Env, name, execUser.Home)
	}
	return nil
}

// withUserEnv returns env with USER and LOGNAME set to name and HOME to
// home, in place of the values env had.
func withUserEnv(env []string, name, home string) []string {
	set := map[string]string{"USER": name, "LOGNAME": name, "HOME": home}
	out := make([]string, 0, len(env)+len(set))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if _, ok := set[key]; ok {
			continue
		}
		out = append(out, kv)
	}
	for _, key := range []string{"USER", "LOGNAME", "HOME"} {
		out = append(out, key+"="+set[key])
	}
	return out
}

// recvFile receives a single file descriptor (and its name) sent over the
// AF_UNIX socket by the container init process, e.g. the console pty master.
func recvFile(socket *os.File) (*os.File, error) {
	const maxNameLen = 4096
	name := make([]byte, maxNameLen)
	oobSpace := unix.CmsgSpace(4)
	oob := make([]byte, oobSpace)

	var (
		n, oobn int
		err     error
	)
	for {
		n, oobn, _, _, err = unix.Recvmsg(int(socket.Fd()), name, oob, unix.MSG_CMSG_CLOEXEC)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		return nil, os.NewSyscallError("recvmsg", err)
	}
	if n >= maxNameLen || oobn != oobSpace {
		return nil, fmt.Errorf("recvfile: unexpected message size (n=%d oobn=%d)", n, oobn)
	}

	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return nil, err
	}

	var fds []int
	for i := range msgs {
		if msgs[i].Header.Type != unix.SCM_RIGHTS {
			continue
		}
		rights, err := unix.ParseUnixRights(&msgs[i])
		if err != nil {
			closeFds(fds)
			return nil, err
		}
		fds = append(fds, rights...)
	}
	if len(fds) != 1 {
		closeFds(fds)
		return nil, fmt.Errorf("recvfile: expected 1 file descriptor, got %d", len(fds))
	}
	return os.NewFile(uintptr(fds[0]), string(name[:n])), nil
}

func closeFds(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}
