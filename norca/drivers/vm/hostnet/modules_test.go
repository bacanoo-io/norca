// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"
)

func TestMissingModules(t *testing.T) {
	sys, lib := t.TempDir(), t.TempDir()
	write := func(name, text string) {
		must.NoError(t, os.WriteFile(filepath.Join(lib, name), []byte(text), 0o644))
	}
	must.NoError(t, os.Mkdir(filepath.Join(sys, "loaded_one"), 0o755))
	write("modules.builtin", "kernel/drivers/net/built_in.ko\nkernel/net/with-dash.ko\n")
	write("modules.dep", "kernel/net/sched/act_mirred.ko: \n"+
		"kernel/net/sched/cls_matchall.ko.xz: kernel/net/only_needed.ko.xz\n"+
		"kernel/net/sched/sch_ingress.ko.zst:\nkernel/drivers/net/veth.ko.gz:\nkernel/net/act_mirred_not.ko:\n")

	missing, err := missingModules(sys, lib, []string{"loaded_one", "built_in", "with_dash", "act_mirred", "cls_matchall", "sch_ingress", "veth"})
	must.NoError(t, err)
	must.SliceEmpty(t, missing)
	missing, err = missingModules(sys, lib, []string{"mirred", "act_mirred", "loaded", "act_mirred_no", "tun"})
	must.NoError(t, err)
	must.Eq(t, []string{"mirred", "loaded", "act_mirred_no", "tun"}, missing)

	// A kernel without modules has only the first list, and one in a container none.
	must.NoError(t, os.Remove(filepath.Join(lib, "modules.dep")))
	missing, err = missingModules(sys, lib, []string{"loaded_one", "built_in", "veth"})
	must.NoError(t, err)
	must.Eq(t, []string{"veth"}, missing)
	missing, err = missingModules(sys, filepath.Join(lib, "nothing"), []string{"loaded_one", "veth"})
	must.NoError(t, err)
	must.Eq(t, []string{"veth"}, missing)
}
