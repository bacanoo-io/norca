// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package users

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"strconv"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-multierror"
)

var globalCache = newCache()

// Lookup returns the user.User entry associated with the given username.
//
// Values are cached up to 1 hour, or 1 minute for failure cases.
//
// A dynamic user name (DynamicPrefix followed by the ID, see
// helper/users/dynamic) is not looked up: the entry is made from the ID,
// with the same GID and no home directory.
func Lookup(username string) (*user.User, error) {
	if u, ok := dynamicUser(username); ok {
		return u, nil
	}
	return globalCache.GetUser(username)
}

// DynamicPrefix starts the name of a dynamic user. A colon cannot be part of
// a user name in /etc/passwd, so the name cannot clash with a real user.
const DynamicPrefix = "norca:"

// DynamicHome is the home directory of a dynamic user: there is none.
const DynamicHome = "/nonexistent"

func dynamicUser(username string) (*user.User, bool) {
	rest, ok := dynamicID(username)
	if !ok {
		return nil, false
	}
	return &user.User{Uid: rest, Gid: rest, Username: username, HomeDir: DynamicHome}, true
}

// dynamicID returns the ID part of a dynamic user name.
func dynamicID(username string) (string, bool) {
	rest, ok := strings.CutPrefix(username, DynamicPrefix)
	if !ok {
		return "", false
	}
	if n, err := strconv.Atoi(rest); err != nil || n <= 0 {
		return "", false
	}
	return rest, true
}

// IsDynamicName reports whether username has the form of a dynamic user
// name, which Lookup turns into the ID in it without looking anything up.
//
// Only the client makes such names, for the ID it took from its pool for a
// task without a user. Whatever takes a user name from a job must refuse
// these: the name would run the task with any ID its author likes.
func IsDynamicName(username string) bool {
	_, ok := dynamicID(username)
	return ok
}

// lock is used to serialize all user lookup at the process level, because
// some NSS implementations are not concurrency safe
var lock sync.Mutex

// internalLookupUser username while holding a global process lock.
func internalLookupUser(username string) (*user.User, error) {
	lock.Lock()
	defer lock.Unlock()
	return user.Lookup(username)
}

// Current returns the current user, acquired while holding a global process
// lock.
func Current() (*user.User, error) {
	lock.Lock()
	defer lock.Unlock()
	return user.Current()
}

// UIDforUser returns the UID for the specified username or returns an error.
//
// Will always fail on Windows and Plan 9.
func UIDforUser(username string) (int, error) {
	u, err := Lookup(username)
	if err != nil {
		return 0, err
	}

	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, fmt.Errorf("error parsing uid: %w", err)
	}

	return uid, nil
}

// WriteFileFor gives the name in dir a new file with these contents, if possible
// owned by the specified user (possibly from Task.User) and with the permissions
// 0o600.
//
// If chowning fails (either due to OS or Nomad being unprivileged), the file
// will be left world readable (0o666), and the reason is logged.
//
// The task can write such a directory while the client works there with more
// rights, so (Norca) what had the name is replaced and never written to:
// see taskfs.Dir.WriteFile.
//
// On failure a multierror with both the original and fallback errors will be
// returned.
//
// See SocketFileFor if writing a unix socket file.
func WriteFileFor(logger hclog.Logger, dir *taskfs.Dir, name string, contents []byte, username string) error {
	// Don't even bother trying to chown to an empty username
	var origErr error
	if username != "" {
		origErr = writeFileFor(dir, name, contents, username)
		if origErr == nil {
			// Success!
			return nil
		}
	}

	// Fallback to world readable
	if err := dir.WriteFile(name, contents, 0o666, taskfs.NoOwner); err != nil {
		if origErr != nil {
			// Return both errors
			return &multierror.Error{
				Errors: []error{origErr, err},
			}
		} else {
			return err
		}
	}

	if origErr != nil {
		logger.Log(fallbackLevel(origErr), "file is readable for all users of the node, its owner could not be set",
			"path", dir.Path(name), "user", username, "error", origErr)
	}
	return nil
}

// fallbackLevel is the level at which a file that did not get its owner is
// logged. That is normal without root, and for a user that only the image of the
// task has.
func fallbackLevel(err error) hclog.Level {
	var unknown user.UnknownUserError
	if os.Geteuid() != 0 || errors.As(err, &unknown) {
		return hclog.Debug
	}
	return hclog.Warn
}

func writeFileFor(dir *taskfs.Dir, name string, contents []byte, username string) error {
	uid, err := UIDforUser(username)
	if err != nil {
		return err
	}
	return dir.WriteFile(name, contents, 0o600, uid)
}

// SocketFileFor creates a unix domain socket file with the specified name in dir
// and, if possible, makes it usable by only the specified user. Failing that it
// will leave the socket open to all users. Non-fatal errors are logged. Closing the
// listener removes the file.
//
// See WriteFileFor if writing a regular file.
func SocketFileFor(logger hclog.Logger, dir *taskfs.Dir, name, username string) (net.Listener, error) {
	path := dir.Path(name)
	udsln, err := dir.Listen(name)
	if err != nil {
		return nil, err
	}

	if username != "" {
		// Try to set perms on socket file to least privileges.
		err := setSocketOwner(udsln, username)
		if err == nil {
			// Success! Exit early
			return udsln, nil
		}

		// This error is expected to always occur in some environments (Windows,
		// non-root agents), so don't log above Trace.
		logger.Trace("failed to set user on socket", "path", path, "user", username, "error", err)
	}

	// Opportunistic least privileges failed above, so make sure anyone can use
	// the socket.
	if err := udsln.Chmod(0o666); err != nil {
		logger.Warn("error setting socket permissions", "path", path, "error", err)
	}

	return udsln, nil
}

func setSocketOwner(udsln *taskfs.Listener, username string) error {
	uid, err := UIDforUser(username)
	if err != nil {
		return err
	}

	if err := udsln.Chown(uid, -1); err != nil {
		return err
	}

	// Awkward situation that is hopefully impossible to reach where we could
	// chown the socket but not change its mode.
	return udsln.Chmod(0o600)
}
