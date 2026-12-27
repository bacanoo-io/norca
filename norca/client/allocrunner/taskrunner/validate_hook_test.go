// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"os/user"
	"runtime"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/stretchr/testify/require"
)

func TestTaskRunner_Validate_UserEnforcement(t *testing.T) {
	ci.Parallel(t)

	taskEnv := taskenv.NewEmptyBuilder().Build()
	conf := config.DefaultConfig()

	// Try to run as root with exec.
	task := &structs.Task{
		Driver: "exec",
		User:   "root",
	}
	if err := validateTask(task, taskEnv, conf); err == nil {
		t.Fatalf("expected error running as root with exec")
	}

	// Try to run a non-blacklisted user with exec.
	task.User = "foobar"
	require.NoError(t, validateTask(task, taskEnv, conf))

	// Try to run as root with docker.
	task.Driver = "docker"
	task.User = "root"
	require.NoError(t, validateTask(task, taskEnv, conf))
}

// The user is what counts, and not how the job writes it.
func TestTaskRunner_Validate_UserSpelling(t *testing.T) {
	ci.Parallel(t)
	taskEnv := taskenv.NewEmptyBuilder().Build()
	conf := config.DefaultConfig()
	check := func(driver, user string) error {
		return validateTask(&structs.Task{Driver: driver, User: user}, taskEnv, conf)
	}

	for _, driver := range []string{"exec", "java", "qemu", "exec2"} {
		for _, user := range []string{"root", "0", "00", "+0", "-0", "0:0", "root:root", "root:0", "0:1000", "root:"} {
			require.ErrorContains(t, check(driver, user), "is disallowed", "%s %s", driver, user)
		}
		// The group root is refused too. Without a user before the colon the drivers take root.
		for _, user := range []string{
			"nobody:root", "nobody:0", "nobody:00", "nobody:+0", "nobody:-0", "1000:0", "1000:root", "nobody:root:x",
			":1000", ":nogroup", ":", ":root",
		} {
			require.ErrorContains(t, check(driver, user), "is disallowed", "%s %s", driver, user)
		}
		for _, user := range []string{
			"", "nobody", "123456:123456", "123456:nogroup", "nobody:nogroup", "no-such-user", "rooted", "nobody:", "nobody:no-such-group", "nobody:rooted",
		} {
			require.NoError(t, check(driver, user), "%s %s", driver, user)
		}
	}
	require.ErrorContains(t, check("exec", "nobody:root"), `group "root"`)
	// For an ID that the node does not know, the drivers take the group root.
	for _, driver := range []string{"exec", "java", "qemu", "exec2"} {
		if runtime.GOOS == "windows" {
			break // a user has no such ID there
		}
		for _, user := range []string{"123456", "+123456", "123456:", "123456::x"} {
			require.ErrorContains(t, check(driver, user), "name a group too", "%s %s", driver, user)
		}
		require.ErrorContains(t, check(driver, "123456"), `as "123456:123456"`)
	}
	require.NoError(t, check("raw_exec", "nobody:root"), "a driver that is not checked")
	require.NoError(t, check("raw_exec", "123456"), "a driver that is not checked")

	// A user of the list has an ID too, and may be written there by it
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("no user nobody here: %v", err)
	}
	require.NoError(t, check("exec", nobody.Uid), "the node knows its group")
	for _, list := range []string{"nobody", nobody.Uid, "nobody,"} {
		conf.Options = map[string]string{"user.denylist": list}
		for _, user := range []string{"nobody", nobody.Uid, "nobody:0", nobody.Uid + ":0"} {
			require.ErrorContains(t, check("exec", user), "is disallowed", "%s %s", list, user)
		}
		// root is allowed here, and so is its group
		for _, user := range []string{"root", "daemon:root", "123456:0", "123456"} {
			require.NoError(t, check("exec", user), "%s %s", list, user)
		}
	}
}

func TestTaskRunner_Validate_ServiceName(t *testing.T) {
	ci.Parallel(t)

	builder := taskenv.NewEmptyBuilder()
	conf := config.DefaultConfig()

	// Create a task with a service for validation
	task := &structs.Task{
		Services: []*structs.Service{
			{
				Name: "ok",
			},
		},
	}

	require.NoError(t, validateTask(task, builder.Build(), conf))

	// Add an env var that should validate
	builder.SetHookEnv("test", map[string]string{"FOO": "bar"})
	task.Services[0].Name = "${FOO}"
	require.NoError(t, validateTask(task, builder.Build(), conf))

	// Add an env var that should *not* validate
	builder.SetHookEnv("test", map[string]string{"BAD": "invalid/in/consul"})
	task.Services[0].Name = "${BAD}"
	require.Error(t, validateTask(task, builder.Build(), conf))
}

// TestTaskRunner_Validate_DynamicUserName checks that the user a job gives
// its task is refused when it has the form of the names the client gives to
// dynamic users: with any driver, since the drivers turn such a name into
// the ID in it.
func TestTaskRunner_Validate_DynamicUserName(t *testing.T) {
	ci.Parallel(t)

	for _, user := range []string{"norca:85000", "norca:1"} {
		err := validateJobUser(user)
		require.ErrorContains(t, err, "is reserved for the dynamic users", user)
	}
	for _, user := range []string{"", "nobody", "norca", "norca:staff", "1000:1000"} {
		require.NoError(t, validateJobUser(user), user)
	}
}
