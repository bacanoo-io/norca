// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

// jobRecord is what the commands that change a job leave behind on a server.
type jobRecord struct {
	Job      *api.Job // nil when the job is purged
	Scale    *api.JobScaleStatusResponse
	Evals    int
	Children int
}

func readJobRecord(t *testing.T, client *api.Client, namespace, jobID string) jobRecord {
	t.Helper()
	q := &api.QueryOptions{Namespace: namespace}

	evals, _, err := client.Jobs().Evaluations(jobID, q)
	must.NoError(t, err)

	// A dispatched or launched job is named after its parent.
	children, _, err := client.Jobs().List(&api.QueryOptions{Namespace: namespace, Prefix: jobID + "/"})
	must.NoError(t, err)
	record := jobRecord{Evals: len(evals), Children: len(children)}

	job, _, err := client.Jobs().Info(jobID, q)
	if err != nil {
		must.StrContains(t, err.Error(), "job not found")
		return record
	}
	record.Job = job
	record.Scale, _, err = client.Jobs().ScaleStatus(jobID, q)
	must.NoError(t, err)
	return record
}

// TestMeta_JobIDByPrefix_SameIDInTwoNamespaces runs the commands that change a
// job against a job ID that two namespaces have. Only the job of the chosen
// namespace may change, and without a choice nothing may.
func TestMeta_JobIDByPrefix_SameIDInTwoNamespaces(t *testing.T) {
	ci.Parallel(t)

	// Without schedulers the evaluations stay as the commands made them, so
	// that a job that was left alone is equal to what it was.
	srv, client, url := testServer(t, false, func(c *agent.Config) {
		c.Server.NumSchedulers = pointer.Of(0)
	})
	defer srv.Shutdown()

	_, err := client.Namespaces().Register(&api.Namespace{Name: "prod"}, nil)
	must.NoError(t, err)

	countOf := func(r jobRecord) int { return *r.Job.TaskGroups[0].Count }

	cases := []struct {
		name    string
		command func(Meta) cli.Command
		// options go before the job, args after it.
		options []string
		args    []string
		prepare func(*api.Job)
		// notFound is the answer for a job that only another namespace has.
		notFound string
		changed  func(t *testing.T, before, after jobRecord)
	}{
		{
			name:     "stop",
			command:  func(m Meta) cli.Command { return &JobStopCommand{Meta: m} },
			options:  []string{"-detach"},
			notFound: "No job(s) with prefix or ID",
			changed: func(t *testing.T, before, after jobRecord) {
				must.NotNil(t, after.Job)
				must.False(t, *before.Job.Stop)
				must.True(t, *after.Job.Stop)
				must.Eq(t, before.Evals+1, after.Evals)
			},
		},
		{
			name:     "stop-purge",
			command:  func(m Meta) cli.Command { return &JobStopCommand{Meta: m} },
			options:  []string{"-detach", "-purge"},
			notFound: "No job(s) with prefix or ID",
			changed: func(t *testing.T, before, after jobRecord) {
				must.NotNil(t, before.Job)
				must.Nil(t, after.Job)
			},
		},
		{
			name:     "revert",
			command:  func(m Meta) cli.Command { return &JobRevertCommand{Meta: m} },
			options:  []string{"-detach"},
			args:     []string{"0"},
			notFound: "No job(s) with prefix or ID",
			changed: func(t *testing.T, before, after jobRecord) {
				must.Eq(t, 1, *before.Job.Version)
				must.Eq(t, 2, *after.Job.Version)
				must.Eq(t, "second", before.Job.Meta["release"])
				must.Eq(t, "first", after.Job.Meta["release"])
			},
		},
		{
			name:     "scale",
			command:  func(m Meta) cli.Command { return &JobScaleCommand{Meta: m} },
			options:  []string{"-detach"},
			args:     []string{"group1", "3"},
			notFound: "No job(s) with prefix or ID",
			changed: func(t *testing.T, before, after jobRecord) {
				must.Eq(t, 1, countOf(before))
				must.Eq(t, 3, countOf(after))
				must.SliceEmpty(t, before.Scale.TaskGroups["group1"].Events)
				must.Len(t, 1, after.Scale.TaskGroups["group1"].Events)
				must.Eq(t, 3, after.Scale.TaskGroups["group1"].Desired)
			},
		},
		{
			name:     "eval",
			command:  func(m Meta) cli.Command { return &JobEvalCommand{Meta: m} },
			options:  []string{"-detach"},
			notFound: "No job(s) with prefix or ID",
			changed: func(t *testing.T, before, after jobRecord) {
				must.Eq(t, before.Evals+1, after.Evals)
			},
		},
		{
			name:     "dispatch",
			command:  func(m Meta) cli.Command { return &JobDispatchCommand{Meta: m} },
			options:  []string{"-detach"},
			prepare:  func(j *api.Job) { j.ParameterizedJob = &api.ParameterizedJobConfig{} },
			notFound: "No job(s) with prefix or ID",
			changed: func(t *testing.T, before, after jobRecord) {
				must.Eq(t, 0, before.Children)
				must.Eq(t, 1, after.Children)
			},
		},
		{
			name:    "periodic-force",
			command: func(m Meta) cli.Command { return &JobPeriodicForceCommand{Meta: m} },
			options: []string{"-detach"},
			prepare: func(j *api.Job) {
				j.Periodic = &api.PeriodicConfig{
					SpecType: pointer.Of(api.PeriodicSpecCron),
					Spec:     pointer.Of("0 0 1 1 *"),
				}
			},
			notFound: "No periodic job(s) with prefix or ID",
			changed: func(t *testing.T, before, after jobRecord) {
				must.Eq(t, 0, before.Children)
				must.Eq(t, 1, after.Children)
			},
		},
	}

	for _, tc := range cases {
		// register gives the job two versions in the namespace.
		register := func(t *testing.T, namespace, jobID string) {
			t.Helper()
			for _, release := range []string{"first", "second"} {
				job := testJob(jobID)
				job.Namespace = pointer.Of(namespace)
				job.Meta = map[string]string{"release": release}
				if tc.prepare != nil {
					tc.prepare(job)
				}
				_, _, err := client.Jobs().Register(job, nil)
				must.NoError(t, err)
			}
		}
		run := func(jobID string, flags ...string) (int, string, string) {
			ui := cli.NewMockUi()
			args := append([]string{"-address=" + url}, flags...)
			args = append(args, tc.options...)
			args = append(args, jobID)
			args = append(args, tc.args...)
			code := tc.command(Meta{Ui: ui}).Run(args)
			return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
		}

		for _, target := range []struct {
			name             string
			flags            []string
			namespace, other string
		}{
			{name: "default when none is named", namespace: "default", other: "prod"},
			{name: "the named one", flags: []string{"-namespace=prod"}, namespace: "prod", other: "default"},
		} {
			t.Run(tc.name+"/"+target.name, func(t *testing.T) {
				jobID := tc.name + "-in-" + target.namespace
				register(t, "default", jobID)
				register(t, "prod", jobID)
				before := readJobRecord(t, client, target.namespace, jobID)
				beforeOther := readJobRecord(t, client, target.other, jobID)

				code, stdout, stderr := run(jobID, target.flags...)
				must.Zero(t, code, must.Sprintf("stdout: %s\nstderr: %s", stdout, stderr))

				tc.changed(t, before, readJobRecord(t, client, target.namespace, jobID))
				must.Eq(t, beforeOther, readJobRecord(t, client, target.other, jobID),
					must.Sprintf("the job in %q changed", target.other))
			})
		}

		t.Run(tc.name+"/refused for all namespaces", func(t *testing.T) {
			jobID := tc.name + "-in-all"
			register(t, "default", jobID)
			register(t, "prod", jobID)
			beforeDefault := readJobRecord(t, client, "default", jobID)
			beforeProd := readJobRecord(t, client, "prod", jobID)

			code, stdout, stderr := run(jobID, "-namespace=*")
			must.One(t, code, must.Sprintf("stdout: %s", stdout))
			must.StrContains(t, stderr, "matched multiple jobs")
			// The answer names the namespaces to choose from.
			must.Eq(t, 2, strings.Count(stderr, jobID+"  "), must.Sprintf("stderr: %s", stderr))
			must.StrContains(t, stderr, "prod")

			must.Eq(t, beforeDefault, readJobRecord(t, client, "default", jobID))
			must.Eq(t, beforeProd, readJobRecord(t, client, "prod", jobID))
		})

		t.Run(tc.name+"/not found in the default one", func(t *testing.T) {
			jobID := tc.name + "-only-in-prod"
			register(t, "prod", jobID)
			before := readJobRecord(t, client, "prod", jobID)

			code, stdout, stderr := run(jobID)
			must.One(t, code, must.Sprintf("stdout: %s", stdout))
			must.StrContains(t, stderr, tc.notFound)
			must.Eq(t, before, readJobRecord(t, client, "prod", jobID))
		})
	}
}

// TestJobPromoteCommand_SameIDInTwoNamespaces has a canary in each of two
// namespaces, under one job ID. Only the one of the named namespace is
// promoted.
func TestJobPromoteCommand_SameIDInTwoNamespaces(t *testing.T) {
	ci.Parallel(t)

	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	_, err := client.Namespaces().Register(&api.Namespace{Name: "prod"}, nil)
	must.NoError(t, err)

	const jobID = "promote-in-two"
	register := func(namespace, release string) {
		job := testJob(jobID)
		job.Type = pointer.Of(api.JobTypeService)
		job.Namespace = pointer.Of(namespace)
		job.TaskGroups[0].Tasks[0].SetConfig("run_for", "10m")
		job.TaskGroups[0].Tasks[0].Env = map[string]string{"RELEASE": release}
		job.Update = &api.UpdateStrategy{
			Canary:         pointer.Of(1),
			MaxParallel:    pointer.Of(1),
			HealthCheck:    pointer.Of("task_states"),
			MinHealthyTime: pointer.Of(time.Millisecond),
		}
		_, _, err := client.Jobs().Register(job, nil)
		must.NoError(t, err)
	}
	latest := func(namespace string) *api.Deployment {
		d, _, err := client.Jobs().LatestDeployment(jobID, &api.QueryOptions{Namespace: namespace})
		must.NoError(t, err)
		return d
	}
	waitFor := func(namespace, what string, ready func(*api.Deployment) bool) {
		t.Helper()
		var last *api.Deployment
		testutil.WaitForResult(func() (bool, error) {
			last = latest(namespace)
			return last != nil && ready(last), nil
		}, func(error) {
			t.Fatalf("no %s in namespace %q, last deployment: %# v", what, namespace, last)
		})
	}

	for _, namespace := range []string{"default", "prod"} {
		register(namespace, "first")
		waitFor(namespace, "first release", func(d *api.Deployment) bool {
			return d.Status == structs.DeploymentStatusSuccessful
		})
		register(namespace, "second")
		waitFor(namespace, "healthy canary", func(d *api.Deployment) bool {
			group := d.TaskGroups["group1"]
			return d.JobVersion == 1 && group.DesiredCanaries == 1 && group.HealthyAllocs == 1
		})
	}
	before := latest("default")
	must.False(t, before.TaskGroups["group1"].Promoted)

	ui := cli.NewMockUi()
	cmd := &JobPromoteCommand{Meta: Meta{Ui: ui}}
	code := cmd.Run([]string{"-address=" + url, "-namespace=prod", "-detach", jobID})
	must.Zero(t, code, must.Sprintf("stderr: %s", ui.ErrorWriter.String()))

	must.True(t, latest("prod").TaskGroups["group1"].Promoted)
	must.Eq(t, before, latest("default"))
}
