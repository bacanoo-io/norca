// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package qemu

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

func TestIsAllowedAccelerator(t *testing.T) {
	ci.Parallel(t)
	for _, name := range []string{"tcg", "kvm", "kvm:tcg", "hvf"} {
		must.True(t, isAllowedAccelerator(name), must.Sprint(name))
	}
	for _, name := range []string{"", "tcg,usb=on", "tcg:", "tcg,,", " tcg", "other"} {
		must.False(t, isAllowedAccelerator(name), must.Sprint(name))
	}
}

// startScript starts a task with a script in the place of QEMU. It returns the arguments of the
// script and its environment, or the error of the start.
func startScript(t *testing.T, conf Config, tc *TaskConfig, change func(*drivers.TaskConfig)) (args, env []string, err error) {
	t.Helper()
	logger, log := dtestutil.NewLog()
	return startScriptLog(t, logger, log, conf, tc, change)
}

func startScriptLog(t *testing.T, logger hclog.Logger, log *dtestutil.Log, conf Config, tc *TaskConfig,
	change func(*drivers.TaskConfig)) (args, env []string, err error) {
	t.Helper()
	bin, out := t.TempDir(), t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done > " + out + "/args\nenv > " + out + "/env\n" +
		"touch " + out + "/done\n"
	must.NoError(t, os.WriteFile(filepath.Join(bin, "qemu-system-x86_64"), []byte(script), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	d := NewQemuDriver(context.Background(), logger).(*Driver)
	d.config = conf
	h := dtestutil.NewDriverHarness(t, d)
	task := &drivers.TaskConfig{
		AllocID: uuid.Generate(), ID: uuid.Generate(), Name: "vm",
		Env: map[string]string{"NORCA_JOB_NAME": "vm", "LD_LIBRARY_PATH": "/none", "ANY": "thing"},
		Resources: &drivers.Resources{NomadResources: &structs.AllocatedTaskResources{
			Memory:   structs.AllocatedMemoryResources{MemoryMB: 512},
			Networks: []*structs.NetworkResource{{}},
		}},
	}
	must.NoError(t, task.EncodeConcreteDriverConfig(tc))
	t.Cleanup(h.MkAllocDir(task, false))
	if change != nil {
		change(task)
	}
	if _, _, err = h.StartTask(task); err != nil {
		return nil, nil, err
	}
	t.Cleanup(func() { _ = h.DestroyTask(task.ID, true) })
	testutil.WaitForResult(func() (bool, error) {
		_, err := os.Stat(filepath.Join(out, "done"))
		return err == nil, err
	}, func(err error) { must.NoError(t, err) })
	lines := func(name string) []string {
		b, err := os.ReadFile(filepath.Join(out, name))
		must.NoError(t, err)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	args = lines("args")
	log.NotContains(t, task, strings.Join(args, " ")) // they may have secrets in them
	return args, lines("env"), nil
}

// A value of the job stays the value it is, and an image is the one that was checked.
func TestQemuDriver_Options(t *testing.T) {
	limits := Config{ImagePaths: []string{"/srv/images"}, ArgsAllowList: []string{"-nodefaults"}}

	for name, tc := range map[string]*TaskConfig{ // each has a format, so that is not what is refused
		"property of the machine": {ImagePath: "local/x.img", Accelerator: "tcg,usb=on", Format: "raw"},
		"protocol":                {ImagePath: "fat:/etc", Args: []string{}, Format: "raw"},
		"link of the task":        {ImagePath: "local/link.img", Format: "raw"},
		"out of the allocation":   {ImagePath: "../../x.img", Format: "raw"},
		"argument":                {ImagePath: "local/x.img", Args: []string{"/dev/sda"}, Format: "raw"},
	} {
		t.Run(name, func(t *testing.T) {
			args, _, err := startScript(t, limits, tc, func(task *drivers.TaskConfig) {
				must.NoError(t, os.Symlink("/etc/hostname", filepath.Join(task.TaskDir().LocalDir, "link.img")))
			})
			if name == "protocol" { // the name of a file in the task directory
				must.NoError(t, err)
				drive := args[slices.Index(args, "-drive")+1]
				must.StrHasPrefix(t, "file=/", drive)
				must.StrContains(t, drive, "/vm/fat:/etc,if=ide,format=raw")
				return
			}
			must.Error(t, err)
		})
	}

	t.Run("commas", func(t *testing.T) {
		var dir string
		args, env, err := startScript(t, limits, &TaskConfig{ImagePath: "local/x.img,format=qcow2", Format: "raw"}, func(task *drivers.TaskConfig) {
			dir = task.TaskDir().LocalDir
			task.DNS = &drivers.DNSConfig{Servers: []string{"127.0.0.1,a=b"}, Searches: []string{"x,c=d"}}
		})
		must.NoError(t, err)
		after := func(option string) string { return args[slices.Index(args, option)+1] }
		must.Eq(t, "file="+dir+"/x.img,,format=qcow2,if=ide,format=raw", after("-drive"))
		must.Eq(t, "x.img,,format=qcow2", after("-name"))
		must.Eq(t, "user,id=user.0,dns=127.0.0.1,,a=b,dnssearch=x,,c=d", after("-netdev"))
		must.SliceContains(t, env, "NORCA_JOB_NAME=vm")
		must.SliceNotContains(t, env, "LD_LIBRARY_PATH=/none")
		must.SliceNotContains(t, env, "ANY=thing")
	})

	t.Run("no limits", func(t *testing.T) {
		args, env, err := startScript(t, Config{}, &TaskConfig{ImagePath: "local/x.img", Args: []string{"/dev/null"}}, nil)
		must.NoError(t, err)
		must.SliceContains(t, args, "/dev/null")
		must.SliceContains(t, env, "ANY=thing")
	})
}

// Any argument can name another image, so with image_paths alone a task has none.
func TestQemuDriver_ArgsWithImagePaths(t *testing.T) {
	paths, list := []string{"/srv/images"}, []string{"-nodefaults"}
	for _, tc := range []struct {
		name    string
		conf    Config
		args    []string
		allowed bool
	}{
		{"image_paths alone", Config{ImagePaths: paths}, []string{"-nodefaults"}, false},
		{"image_paths alone, no args", Config{ImagePaths: paths}, nil, true},
		{"image_paths alone, empty args", Config{ImagePaths: paths}, []string{}, true},
		{"both", Config{ImagePaths: paths, ArgsAllowList: list}, []string{"-nodefaults"}, true},
		{"args_allowlist alone", Config{ArgsAllowList: list}, []string{"-nodefaults"}, true},
		{"empty image_paths", Config{ImagePaths: []string{}}, []string{"-nodefaults"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := startScript(t, tc.conf, &TaskConfig{ImagePath: "local/x.img", Format: "raw", Args: tc.args}, nil)
			if tc.allowed {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, "image_paths")
			must.ErrorContains(t, err, "args_allowlist")
		})
	}
}

// Where the operator limits the images or the options, no variable of the job reaches QEMU, from
// wherever the job sets it, and the log names what it does not get.
func TestQemuDriver_Environment(t *testing.T) {
	alloc := mock.Alloc()
	alloc.Job.Meta = map[string]string{"KEY": "dispatched"}
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Env = map[string]string{"OF_BLOCK": "secret"}
	ofJob := []string{"OF_BLOCK=secret", "OF_TEMPLATE=secret", "OF_HOOK=secret", "OF_DEVICE=secret"}
	const note = "QEMU gets only the variables"

	for _, tc := range []struct {
		name    string
		conf    Config
		limited bool
	}{
		{"image_paths", Config{ImagePaths: []string{"/srv/images"}}, true},
		{"args_allowlist", Config{ArgsAllowList: []string{"-nodefaults"}}, true},
		{"both", Config{ImagePaths: []string{"/srv/images"}, ArgsAllowList: []string{"-nodefaults"}}, true},
		{"none", Config{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, log := dtestutil.NewLog()
			_, env, err := startScriptLog(t, logger, log, tc.conf, &TaskConfig{ImagePath: "local/x.img", Format: "raw"}, func(cfg *drivers.TaskConfig) {
				cfg.Env = taskenv.NewBuilder(mock.Node(), alloc, task, "global").
					SetTemplateEnv(map[string]string{"OF_TEMPLATE": "secret"}).
					SetHookEnv("secrets", map[string]string{"OF_HOOK": "secret"}).
					SetDeviceHookEnv("devices", map[string]string{"OF_DEVICE": "secret"}).
					Build().Map()
			})
			must.NoError(t, err)
			must.SliceContains(t, env, "NORCA_META_KEY=dispatched")
			must.SliceContains(t, env, "NORCA_ALLOC_ID="+alloc.ID)
			for _, v := range ofJob {
				must.Eq(t, tc.limited, !slices.Contains(env, v), must.Sprint(v))
			}
			must.Eq(t, tc.limited, strings.Contains(log.String(), note))
			must.Eq(t, tc.limited, strings.Contains(log.String(), "OF_BLOCK, OF_DEVICE, OF_HOOK, OF_TEMPLATE"))
			must.StrNotContains(t, log.String(), "secret")
		})
	}
}

// Where the operator limits the images, QEMU opens only one of a format that names no other file,
// and does not find the format out by itself.
func TestQemuDriver_Format(t *testing.T) {
	limits := Config{ImagePaths: []string{"/srv/images"}}
	for _, tc := range []struct {
		name, format string
		conf         Config
		drive, err   string // the end of the option, or a part of the error
	}{
		{"raw", "raw", limits, ",if=ide,format=raw", ""},
		{"vdi", "vdi", limits, ",if=ide,format=vdi", ""},
		{"vhdx", "vhdx", limits, ",if=ide,format=vhdx", ""},
		{"vpc", "vpc", limits, ",if=ide,format=vpc", ""},
		{"backing file or data file", "qcow2", limits, "", "qemu-img convert"},
		{"backing file, qcow", "qcow", limits, "", "qemu-img convert"},
		{"backing file, qed", "qed", limits, "", "qemu-img convert"},
		{"descriptor", "vmdk", limits, "", "qemu-img convert"},
		{"directory of the host", "vvfat", limits, "", "Unsupported format"},
		{"other spelling", "RAW", limits, "", "Unsupported format"},
		{"not given", "", limits, "", "needs a format"},

		{"no limits, not given", "", Config{}, ",if=ide", ""},
		{"no limits, given", "qcow2", Config{}, ",if=ide,format=qcow2", ""},
		{"no limits, no image format", "vvfat", Config{}, "", "Unsupported format"},
		{"no limits, more than a format", "raw,readonly=on", Config{}, "", "Unsupported format"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, _, err := startScript(t, tc.conf, &TaskConfig{ImagePath: "local/x.img", Format: tc.format}, nil)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				return
			}
			must.NoError(t, err)
			must.StrHasSuffix(t, "/local/x.img"+tc.drive, args[slices.Index(args, "-drive")+1])
		})
	}
}
