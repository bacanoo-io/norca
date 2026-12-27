// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// TestAgent_TemplateServices_Namespaces renders the native services into the
// files of two tasks. Both namespaces have a service of the same name. A file
// lists the instances of the namespace of its task and no other, and follows
// them.
func TestAgent_TemplateServices_Namespaces(t *testing.T) {
	ci.Parallel(t)

	agent := NewTestAgent(t, t.Name(), func(c *Config) { c.ACL.Enabled = true })
	t.Cleanup(agent.Shutdown)
	testutil.WaitForLeader(t, agent.RPC)
	client := agent.Client()
	client.SetSecretID(agent.RootToken.SecretID)

	namespaces := []string{"default", "prod"}
	_, err := client.Namespaces().Register(&api.Namespace{Name: "prod"}, nil)
	must.NoError(t, err)

	register := func(namespace, name string, change func(*api.TaskGroup)) {
		t.Helper()
		task := api.NewTask("main", "mock_driver").
			SetConfig("run_for", "10m").
			Require(&api.Resources{CPU: pointer.Of(20), MemoryMB: pointer.Of(20)})
		group := api.NewTaskGroup("main", 1).AddTask(task).
			RequireDisk(&api.EphemeralDisk{SizeMB: pointer.Of(200)})
		change(group)
		job := api.NewServiceJob(name, name, "global", 50).AddDatacenter("dc1").AddTaskGroup(group)
		job.Namespace = pointer.Of(namespace)
		// No deployments: one that runs would refuse the scaling below.
		job.Update = &api.UpdateStrategy{MaxParallel: pointer.Of(0)}
		_, _, err := client.Jobs().Register(job, nil)
		must.NoError(t, err)
	}
	// running returns the IDs of the running allocations of a job.
	running := func(namespace, jobID string) []string {
		t.Helper()
		allocs, _, err := client.Jobs().Allocations(jobID, false, &api.QueryOptions{Namespace: namespace})
		must.NoError(t, err)
		var ids []string
		for _, alloc := range allocs {
			if alloc.ClientStatus == api.AllocClientStatusRunning && alloc.DesiredStatus == api.AllocDesiredStatusRun {
				ids = append(ids, alloc.ID)
			}
		}
		slices.Sort(ids)
		return ids
	}

	for _, namespace := range namespaces {
		register(namespace, "db", func(group *api.TaskGroup) {
			for _, name := range []string{"db", "only-" + namespace} {
				group.Services = append(group.Services, &api.Service{
					Name: name, Provider: "nomad", PortLabel: "1000", Address: "127.0.0.1",
				})
			}
		})
		register(namespace, "reader", func(group *api.TaskGroup) {
			group.Tasks[0].Templates = []*api.Template{{
				DestPath:   pointer.Of("local/services"),
				ChangeMode: pointer.Of("noop"),
				EmbeddedTmpl: pointer.Of(`{{range nomadServices}}service {{.Name}}
{{end}}{{range nomadService "db"}}instance {{.AllocID}}
{{end}}`),
			}}
		})
	}

	// rendered returns the sorted lines of the file of the reader.
	rendered := func(namespace string) ([]string, error) {
		readers := running(namespace, "reader")
		if len(readers) != 1 {
			return nil, fmt.Errorf("%d running readers", len(readers))
		}
		q := &api.QueryOptions{Namespace: namespace}
		alloc, _, err := client.Allocations().Info(readers[0], q)
		if err != nil {
			return nil, err
		}
		file, err := client.AllocFS().Cat(alloc, "main/local/services", q)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		content, err := io.ReadAll(file)
		if err != nil {
			return nil, err
		}
		lines := strings.Split(strings.TrimSpace(string(content)), "\n")
		slices.Sort(lines)
		return lines, nil
	}
	// expect waits until the job has so many instances and the file of the
	// reader next to it lists them, and returns its lines.
	expect := func(namespace string, instances int) []string {
		t.Helper()
		var want []string
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error {
				want = nil
				for _, id := range running(namespace, "db") {
					want = append(want, "instance "+id)
				}
				if len(want) != instances {
					return fmt.Errorf("%d instances in %q, not %d", len(want), namespace, instances)
				}
				want = append(want, "service db", "service only-"+namespace)
				got, err := rendered(namespace)
				if err != nil {
					return fmt.Errorf("the file in %q: %w", namespace, err)
				}
				if !slices.Equal(want, got) {
					return fmt.Errorf("the file in %q has %q, not %q", namespace, got, want)
				}
				return nil
			}),
			wait.Timeout(testutil.Timeout(30*time.Second)),
			wait.Gap(100*time.Millisecond),
		))
		return want
	}

	first := expect("default", 1)
	prod := expect("prod", 1)
	must.NotEq(t, first, prod)

	scale := func(count int) {
		t.Helper()
		_, _, err := client.Jobs().Scale("db", "main", &count, "", false, nil, nil)
		must.NoError(t, err)
	}
	scale(2)
	expect("default", 2)
	scale(1)
	expect("default", 1)

	// The other namespace did not change, and its file did not either.
	must.Eq(t, prod, expect("prod", 1))
}
