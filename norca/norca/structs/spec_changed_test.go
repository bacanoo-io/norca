// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"reflect"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func filledJob() *Job {
	job, n := new(Job), 0
	fill(reflect.ValueOf(job).Elem(), &n)
	job.Canonicalize()
	return job
}

// A job that is registered again as it is gets no new version.
func TestJob_SpecChanged_SameJob(t *testing.T) {
	ci.Parallel(t)

	must.False(t, filledJob().SpecChanged(filledJob()))
	must.False(t, new(Job).SpecChanged(new(Job)))

	t.Run("scaling policy without a target", func(t *testing.T) {
		job := filledJob()
		job.TaskGroups[0].Scaling.Target = nil
		must.False(t, job.SpecChanged(job.Copy()))
		must.False(t, job.SpecChanged(job))
	})

	t.Run("time zone whose clock has changed since", func(t *testing.T) {
		job := filledJob()
		job.Periodic.TimeZone = "Europe/Budapest"
		job.Canonicalize()
		stored := job.Copy()
		stored.Periodic.location = time.FixedZone("Europe/Budapest", 3600)
		must.False(t, stored.SpecChanged(job))
		must.False(t, job.SpecChanged(stored))

		job.Periodic.TimeZone = "Europe/London"
		job.Canonicalize()
		must.True(t, stored.SpecChanged(job))
		job.Periodic = nil
		must.True(t, stored.SpecChanged(job))
		must.True(t, job.SpecChanged(stored))
	})
}

// forEachList calls do with each list and map below v set to an empty one, and to nothing.
func forEachList(path string, v reflect.Value, do func(path string)) {
	try := func(change reflect.Value, to string) {
		old := reflect.New(v.Type()).Elem()
		old.Set(v)
		v.Set(change)
		do(path + " " + to)
		v.Set(old)
	}
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			forEachList(path, v.Elem(), do)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				forEachList(path+"."+v.Type().Field(i).Name, v.Field(i), do)
			}
		}
	case reflect.Slice:
		try(reflect.MakeSlice(v.Type(), 0, 0), "empty")
		try(reflect.Zero(v.Type()), "nil")
		for i := range v.Len() {
			forEachList(path+"[]", v.Index(i), do)
		}
	case reflect.Map:
		try(reflect.MakeMap(v.Type()), "empty")
		try(reflect.Zero(v.Type()), "nil")
		for _, k := range v.MapKeys() {
			if e := v.MapIndex(k); e.Kind() == reflect.Pointer {
				forEachList(path+"{}", e, do)
			}
		}
	}
}

func TestJob_SpecChanged_EmptyLists(t *testing.T) {
	ci.Parallel(t)

	job := filledJob()
	forEachList("Job", reflect.ValueOf(job).Elem(), func(path string) {
		if job.SpecChanged(job) {
			t.Errorf("the same job is another one with %s", path)
		}
	})
}
