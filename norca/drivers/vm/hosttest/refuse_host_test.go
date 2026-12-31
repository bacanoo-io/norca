// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

package hosttest

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// configVariable is "yes" if a test may change the settings of libvirt and put them back.
const configVariable = "NORCA_VM_TEST_CHANGE_CONFIG"

// While QEMU would run as root, no VM starts, and the node says why.
func TestHost_QEMUAsRoot(t *testing.T) {
	if needs(t, configVariable) != "yes" {
		t.Skip(configVariable + " is not yes")
	}
	b := onlyCirros(t)
	const file = "/etc/libvirt/qemu.conf"
	before, err := os.ReadFile(file)
	must.NoError(t, err)
	restart := func() {
		command(t, "systemctl", "restart", daemonName()+".service")
		time.Sleep(4 * time.Second) // systemd starts a service only a few times in 10 s
	}
	t.Cleanup(func() {
		must.NoError(t, os.WriteFile(file, before, 0o600)) // the rights of a file that is there stay
		restart()
	})
	must.NoError(t, os.WriteFile(file, append(before, "\nuser = \"root\"\n"...), 0o600))
	restart()
	p := newProcess(t, b.with, "SSL_CERT_FILE="+b.images.ca)
	_, err = p.do(&order{Do: "healthy", Timeout: 20 * time.Second})
	must.Error(t, err)
	t.Log(err)
	must.StrContains(t, err.Error(), "root")
	v := b.task()
	_, err = p.do(&order{Do: "start", Task: v})
	must.Error(t, err)
	t.Log(err)
	must.True(t, strings.Contains(err.Error(), "root"), must.Sprint(err))
	must.Zero(t, qemuOf(t, v.AllocID))
}
