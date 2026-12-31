// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// imageDriver is a driver that loads images.
type imageDriver struct {
	drivers.DriverPlugin
	prepare func(context.Context, *drivers.ImageRequest) error
}

func (d imageDriver) PrepareImage(ctx context.Context, r *drivers.ImageRequest) error {
	return d.prepare(ctx, r)
}

// RecoverTask goes on with the task that still runs in this process.
func (d imageDriver) RecoverTask(handle *drivers.TaskHandle) error {
	_, err := d.InspectTask(handle.Config.ID)
	return err
}

// imageDriverManager has a driver "vm" that loads images, and otherwise does what the mock
// driver does.
type imageDriverManager struct {
	drivermanager.Manager
	prepare func(context.Context, *drivers.ImageRequest) error
}

func (m imageDriverManager) Dispense(name string) (drivers.DriverPlugin, error) {
	if name != "vm" {
		return m.Manager.Dispense(name)
	}
	plugin, err := m.Manager.Dispense("mock_driver")
	return imageDriver{plugin, m.prepare}, err
}

// imageServer answers the question for the source of an image. Without answer it gives one
// that does not matter.
type imageServer struct {
	answer func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error)
}

func (s imageServer) RPC(method string, args, reply any) error {
	if method != "VM.ImageSource" {
		return fmt.Errorf("the hook called %s", method)
	}
	if s.answer == nil {
		reply.(*structs.VMImageSourceResponse).Image = &structs.VMImageSource{URL: "https://example.com/x"}
		return nil
	}
	image, err := s.answer(args.(*structs.VMImageSourceRequest))
	reply.(*structs.VMImageSourceResponse).Image = image
	return err
}

// imageEvents records the events of the progress as the task runner keeps them: an event
// takes the place of the one before.
type imageEvents struct {
	mu   sync.Mutex
	kept []*structs.TaskEvent
	all  []*structs.TaskEvent
}

func (e *imageEvents) replace(old, event *structs.TaskEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n := len(e.kept); n > 0 && e.kept[n-1] == old {
		e.kept = e.kept[:n-1]
	}
	e.kept = append(e.kept, event)
	e.all = append(e.all, event)
}

func (e *imageEvents) texts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, event := range e.all {
		out = append(out, event.DriverMessage)
	}
	return out
}

func testImageHook(t *testing.T, server imageServer, prepare func(context.Context, *drivers.ImageRequest) error) (*vmImageHook, *imageEvents) {
	events := &imageEvents{}
	return &vmImageHook{
		driver:     imageDriver{prepare: prepare},
		rpc:        server,
		region:     "global",
		nodeSecret: "secret-of-the-node",
		running:    func() bool { return false },
		event:      events.replace,
		logger:     testlog.HCLogger(t),
	}, events
}

func imagePrestart(ctx context.Context, h *vmImageHook) (*interfaces.TaskPrestartResponse, error) {
	alloc := mock.Alloc()
	resp := &interfaces.TaskPrestartResponse{}
	return resp, h.Prestart(ctx, &interfaces.TaskPrestartRequest{Alloc: alloc, Task: alloc.Job.TaskGroups[0].Tasks[0]}, resp)
}

func TestVMImageHook_ProgressIsAnEvent(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		var late func(string)
		h, events := testImageHook(t, imageServer{}, func(_ context.Context, r *drivers.ImageRequest) error {
			at := func(d time.Duration, text string) {
				time.Sleep(time.Until(begin.Add(d)))
				synctest.Wait()
				r.Progress(text)
			}
			at(0, "a")
			at(time.Second, "b")
			at(2*time.Second, "c") // comes after 5 s, although nothing else is reported then
			at(20*time.Second, "c")
			at(20*time.Second, "") // both say nothing new
			at(21*time.Second, "d")
			at(22*time.Second, "e")
			at(23*time.Second, "d")
			at(40*time.Second, "f")
			at(41*time.Second, "g") // the last one comes at once
			late = r.Progress
			return nil
		})
		_, err := imagePrestart(t.Context(), h)
		must.NoError(t, err)
		time.Sleep(time.Minute)
		late("late")
		synctest.Wait()

		must.Eq(t, []string{"a", "c", "d", "f", "g"}, events.texts())
		for i, second := range []int{0, 5, 21, 40, 41} {
			event := events.all[i]
			must.Eq(t, structs.TaskDriverMessage, event.Type)
			must.Eq(t, time.Duration(second)*time.Second, time.Duration(event.Time-begin.UnixNano()), must.Sprint(event.DriverMessage))
		}
		must.Len(t, 1, events.kept) // the user finds how far it is, and not each step
	})
}

// A driver reports from many places at once, also when the load ends.
func TestVMImageHook_ProgressFromManyPlaces(t *testing.T) {
	ci.Parallel(t)
	var wg sync.WaitGroup
	h, events := testImageHook(t, imageServer{}, func(_ context.Context, r *drivers.ImageRequest) error {
		for i := range 20 {
			wg.Go(func() {
				for j := range 100 {
					r.Progress(fmt.Sprint(i, j))
				}
			})
		}
		return nil
	})
	_, err := imagePrestart(t.Context(), h)
	must.NoError(t, err)
	n := len(events.texts())
	wg.Wait()
	must.Between(t, 0, n, 2)
	must.Len(t, n, events.texts())
}

func TestVMImageHook_LastProgressAlwaysComes(t *testing.T) {
	ci.Parallel(t)
	for name, end := range map[string]error{"an error": errors.New("no space"), "a kill": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h, events := testImageHook(t, imageServer{}, func(_ context.Context, r *drivers.ImageRequest) error {
				r.Progress("loaded 10 %")
				r.Progress("loaded 20 %")
				r.Progress("loaded 30 %")
				if errors.Is(end, context.Canceled) {
					cancel()
				}
				return end
			})
			_, err := imagePrestart(ctx, h)
			must.Eq(t, end != context.Canceled, err != nil)
			must.Eq(t, []string{"loaded 10 %", "loaded 30 %"}, events.texts())
		})
	}
}

func TestVMImageHook_OtherDriversHaveNoHook(t *testing.T) {
	ci.Parallel(t)
	for driver, want := range map[string]bool{"mock_driver": false, "vm": true} {
		alloc := imageAlloc(1)
		task := alloc.Job.TaskGroups[0].Tasks[0]
		task.Driver = driver
		task.Templates = []*structs.Template{{EmbeddedTmpl: "x", DestPath: "local/x", ChangeMode: structs.TemplateChangeModeNoop}}
		conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
		defer cleanup()
		conf.DriverManager = imageDriverManager{Manager: conf.DriverManager}
		tr, err := NewTaskRunner(conf)
		must.NoError(t, err)

		var names []string
		for _, hook := range tr.runnerHooks {
			names = append(names, hook.Name())
		}
		i := slices.Index(names, "vm_image")
		must.Eq(t, want, i >= 0)
		if want {
			// A template that waits for its data does not hold the image back for nothing
			must.Eq(t, templateHookName, names[i-1])
			// What it logs has the name of the task already
			implied := tr.runnerHooks[i].(*vmImageHook).logger.ImpliedArgs()
			at := slices.Index(implied, any("task"))
			must.GreaterEq(t, 0, at)
			must.Eq(t, any(task.Name), implied[at+1])
		}
	}
}

// The servers are asked before the driver, with the ID of the node, and the driver gets their
// answer without another question.
func TestVMImageHook_AsksTheServers(t *testing.T) {
	ci.Parallel(t)
	var asked []*structs.VMImageSourceRequest
	image := &structs.VMImageSource{Name: "company/debian-13", Digest: "sha256:1", URL: "https://example.com/x"}
	var got *drivers.ImageRequest
	h, events := testImageHook(t, imageServer{func(r *structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
		asked = append(asked, r)
		return image, nil
	}}, func(ctx context.Context, r *drivers.ImageRequest) error {
		must.Len(t, 1, asked)
		got = r
		for range 2 {
			source, err := r.Source(ctx)
			must.NoError(t, err)
			must.Eq(t, image, source)
		}
		return nil
	})
	alloc := mock.Alloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Config = map[string]any{"image": "company/${meta.x}"}
	alloc.ModifyIndex = 1234
	must.NoError(t, h.Prestart(t.Context(), &interfaces.TaskPrestartRequest{Alloc: alloc, Task: task}, &interfaces.TaskPrestartResponse{}))

	must.Eq(t, []*structs.VMImageSourceRequest{{
		AllocID: alloc.ID, Task: task.Name, MinIndex: 1234,
		QueryOptions: structs.QueryOptions{Region: "global", AuthToken: "secret-of-the-node"},
	}}, asked)
	must.Eq(t, alloc.ID, got.AllocID)
	must.Eq(t, task.Name, got.Task)
	must.Eq(t, map[string]any{"image": "company/${meta.x}"}, got.Config)
	must.Len(t, 0, events.all)
}

// The kill of the task and the end of the client do not wait for servers that do not answer.
func TestVMImageHook_QuestionEndsWithItsContext(t *testing.T) {
	ci.Parallel(t)
	never := make(chan struct{})
	defer close(never)
	h, events := testImageHook(t, imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
		<-never
		return nil, nil
	}}, func(context.Context, *drivers.ImageRequest) error {
		t.Error("the driver was called")
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(10*time.Millisecond, cancel)
	_, err := imagePrestart(ctx, h)
	must.NoError(t, err)
	must.Len(t, 0, events.all)
}

// They do not wait for the next question either.
func TestVMImageHook_WaitEndsWithItsContext(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		h, _ := testImageHook(t, imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
			return nil, structs.ErrNoLeader
		}}, func(context.Context, *drivers.ImageRequest) error {
			t.Error("the driver was called")
			return nil
		})
		const kill = time.Hour + time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), kill)
		defer cancel()
		begin := time.Now()
		_, err := imagePrestart(ctx, h)
		must.NoError(t, err)
		must.Eq(t, kill, time.Since(begin))
	})
}

const (
	imageBlocked = `the image "company/debian-13" is blocked by an administrator`
	imageChanged = `the source "company" has another image with the name "debian-13" now`
)

// Three kinds of answers: the task ends, also if the host has its image; only a host with the
// image can start it; or the start waits.
func TestVMImageHook_Answers(t *testing.T) {
	ci.Parallel(t)
	const ends, cacheOnly, waits = "ends", "cache only", "waits"
	coded := structs.NewErrRPCCoded
	for name, tc := range map[string]struct {
		answer error
		want   string
		text   string
	}{
		"blocked":           {coded(structs.VMImageBlockedCode, imageBlocked), ends, imageBlocked},
		"permission denied": {fmt.Errorf("rpc error: the allocation has ended: %w", structs.ErrPermissionDenied), ends, "the allocation has ended: Permission denied"},

		"another image":             {coded(http.StatusNotFound, imageChanged), cacheOnly, imageChanged},
		"no right to the source":    {coded(structs.VMImageNoSourceCode, "not for this namespace"), cacheOnly, "not for this namespace"},
		"no leader":                 {structs.ErrNoLeader, waits, "No cluster leader"},
		"a new leader":              {structs.ErrNotReadyForConsistentReads, waits, "Not ready to serve consistent reads"},
		"a leader without a quorum": {errors.New("rpc error: consistent read: leadership not confirmed: leadership lost"), waits, "leadership not confirmed"},
		"a broken connection":       {errors.New("rpc error: EOF"), waits, "EOF"},
		"a refused connection":      {errors.New("rpc error: failed to get conn: dial tcp 192.0.2.1:4647: connection refused"), waits, "connection refused"},
		"no server":                 {errors.New("no servers"), waits, "no servers"},
		"403, not of the image":     {coded(http.StatusForbidden, "node RPCs stay in their region"), waits, "node RPCs stay in their region"},
		"429":                       {coded(http.StatusTooManyRequests, "slowly"), waits, "slowly"},
		"500":                       {coded(http.StatusInternalServerError, "x 404,423"), waits, "x 404,423"},
		"an address in the text":    {errors.New("rpc error: https://u:s3cret@h/x"), waits, "rpc error: <address>"},
		"no error and no image":     {nil, waits, "has no source"},
	} {
		for _, onHost := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, on the host: %v", name, onHost), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					begin := time.Now()
					questions, loads := 0, 0
					h, events := testImageHook(t, imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
						questions++
						if time.Since(begin) > time.Hour {
							return &structs.VMImageSource{URL: "https://example.com/x"}, nil
						}
						return nil, tc.answer
					}}, func(ctx context.Context, r *drivers.ImageRequest) error {
						loads++
						if onHost {
							return nil
						}
						if _, err := r.Source(ctx); err != nil {
							return fmt.Errorf("the image is not on the host: %w", err)
						}
						return nil
					})
					_, err := imagePrestart(t.Context(), h)

					must.Eq(t, tc.want != ends, loads == 1)
					if tc.want == waits {
						must.NoError(t, err)
						must.Between(t, time.Hour, time.Since(begin), time.Hour+askRetryLimit)
						must.Between(t, 100, questions, 260) // not all nodes at once, and not too often
						must.Len(t, 1, events.all)
						must.StrContains(t, events.texts()[0], "the start waits")
						must.StrContains(t, events.texts()[0], tc.text)
						must.StrNotContains(t, events.texts()[0], "RPC Error::")
						return
					}
					must.Eq(t, 1, questions)
					must.Eq(t, begin, time.Now())
					must.Len(t, 0, events.all)
					if tc.want == cacheOnly && onHost {
						must.NoError(t, err)
						return
					}
					must.ErrorContains(t, err, tc.text)
					must.StrNotContains(t, err.Error(), "RPC Error::")
					must.False(t, structs.IsRecoverable(err))
					var hookErr *hookError
					must.True(t, errors.As(err, &hookErr))
					must.Eq(t, structs.TaskDriverFailure, hookErr.taskEvent.Type)
					must.Eq(t, err.Error(), hookErr.taskEvent.DriverError)
				})
			})
		}
	}
}

// A load can take hours, and an administrator can block the image meanwhile. So the servers are
// asked again after it, by the same rules. A start with the image on the host asks once.
func TestVMImageHook_AsksAgainAfterALoad(t *testing.T) {
	ci.Parallel(t)
	coded := structs.NewErrRPCCoded
	for name, tc := range map[string]struct {
		load      time.Duration
		then      []error // the answers after the first one, the last one stays
		questions int
		err       string // "" if the VM starts
	}{
		"on the host":         {time.Second, []error{coded(structs.VMImageBlockedCode, imageBlocked)}, 1, ""},
		"nothing changed":     {30 * time.Minute, []error{nil}, 2, ""},
		"blocked":             {30 * time.Minute, []error{coded(structs.VMImageBlockedCode, imageBlocked)}, 2, imageBlocked},
		"blocked, short load": {1001 * time.Millisecond, []error{coded(structs.VMImageBlockedCode, imageBlocked)}, 2, imageBlocked},
		"the end":             {30 * time.Minute, []error{structs.ErrPermissionDenied}, 2, "Permission denied"},
		"another image":       {30 * time.Minute, []error{coded(http.StatusNotFound, imageChanged)}, 2, ""},
		"no right any more":   {30 * time.Minute, []error{coded(structs.VMImageNoSourceCode, "x")}, 2, ""},
		"no leader, then ok":  {30 * time.Minute, []error{structs.ErrNoLeader, structs.ErrNoLeader, nil}, 4, ""},
		"no leader, then blocked": {30 * time.Minute,
			[]error{structs.ErrNoLeader, coded(structs.VMImageBlockedCode, imageBlocked)}, 3, imageBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				questions, loads := 0, 0
				h, _ := testImageHook(t, imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
					questions++
					if questions == 1 {
						return &structs.VMImageSource{URL: "https://example.com/x"}, nil
					}
					return &structs.VMImageSource{URL: "https://example.com/x"}, tc.then[min(questions-2, len(tc.then)-1)]
				}}, func(context.Context, *drivers.ImageRequest) error {
					loads++
					time.Sleep(tc.load)
					return nil
				})
				_, err := imagePrestart(t.Context(), h)
				must.Eq(t, tc.questions, questions)
				must.Eq(t, 1, loads)
				if tc.err == "" {
					must.NoError(t, err)
					return
				}
				must.ErrorContains(t, err, tc.err)
				must.False(t, structs.IsRecoverable(err))
			})
		})
	}
}

// The driver keeps a prepared image for some minutes only. After a longer wait for the servers
// the image can be gone, so it is prepared again. There is a new round only if both the load
// and the wait took long.
func TestVMImageHook_PreparesAgainAfterALongWait(t *testing.T) {
	ci.Parallel(t)
	type round struct{ load, wait time.Duration } // wait is that of the question after the load
	for name, tc := range map[string]struct {
		rounds    []round
		end       error // the last answer
		kill      time.Duration
		loads     int
		questions int
	}{
		"short wait":             {rounds: []round{{time.Minute, 4 * time.Minute}}, loads: 1, questions: 2},
		"still there":            {rounds: []round{{time.Minute, time.Hour}, {time.Second, 0}}, loads: 2, questions: 2},
		"loaded again":           {rounds: []round{{time.Minute, time.Hour}, {time.Minute, 0}}, loads: 2, questions: 3},
		"twice":                  {rounds: []round{{time.Minute, time.Hour}, {time.Minute, time.Hour}, {time.Second, 0}}, loads: 3, questions: 3},
		"blocked after the wait": {rounds: []round{{time.Minute, time.Hour}}, end: structs.NewErrRPCCoded(structs.VMImageBlockedCode, imageBlocked), loads: 1, questions: 2},
		"killed in the wait":     {rounds: []round{{time.Minute, time.Hour}}, kill: 30 * time.Minute, loads: 1, questions: 2},
		"killed in the load":     {rounds: []round{{time.Minute, time.Hour}, {time.Hour, 0}}, kill: 90 * time.Minute, loads: 2, questions: 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				questions, loads := 0, 0
				h, _ := testImageHook(t, imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
					questions++
					if questions > 1 {
						time.Sleep(tc.rounds[loads-1].wait)
						if tc.end != nil {
							return nil, tc.end
						}
					}
					return &structs.VMImageSource{URL: fmt.Sprintf("https://example.com/%d", questions)}, nil
				}}, func(ctx context.Context, r *drivers.ImageRequest) error {
					image, err := r.Source(ctx)
					must.NoError(t, err)
					must.Eq(t, fmt.Sprintf("https://example.com/%d", questions), image.URL) // the latest one
					loads++
					select {
					case <-time.After(tc.rounds[loads-1].load):
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
				ctx, cancel := t.Context(), func() {}
				if tc.kill > 0 {
					ctx, cancel = context.WithTimeout(ctx, tc.kill)
				}
				defer cancel()
				begin := time.Now()
				_, err := imagePrestart(ctx, h)
				if tc.end != nil {
					must.ErrorContains(t, err, imageBlocked)
				} else {
					must.NoError(t, err)
				}
				synctest.Wait() // a question that nobody waits for has its number by now
				must.Eq(t, tc.loads, loads)
				must.Eq(t, tc.questions, questions)
				if tc.kill > 0 {
					must.Eq(t, tc.kill, time.Since(begin))
				}
				time.Sleep(2 * time.Hour) // the question that nobody waits for ends
			})
		})
	}
}

// A kill while the servers are asked again ends the wait too, and is no failure.
func TestVMImageHook_SecondWaitEndsWithItsContext(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		questions := 0
		h, _ := testImageHook(t, imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
			if questions++; questions > 1 {
				return nil, structs.ErrNoLeader
			}
			return &structs.VMImageSource{URL: "https://example.com/x"}, nil
		}}, func(context.Context, *drivers.ImageRequest) error {
			time.Sleep(time.Minute)
			return nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		begin := time.Now()
		_, err := imagePrestart(ctx, h)
		must.NoError(t, err)
		must.Eq(t, time.Hour, time.Since(begin))
	})
}

func TestVMImageHook_ErrorOfTheDriver(t *testing.T) {
	ci.Parallel(t)
	for text, tc := range map[string]struct {
		err         error
		recoverable bool
	}{
		"no space in the pool": {errors.New("no space in the pool"), true},
		"root_size is smaller": {fmt.Errorf("image: %w", structs.NewRecoverableError(errors.New("root_size is smaller"), false)), false},
	} {
		h, _ := testImageHook(t, imageServer{}, func(context.Context, *drivers.ImageRequest) error { return tc.err })
		resp, err := imagePrestart(t.Context(), h)
		must.ErrorContains(t, err, "failed to load the image: ")
		must.ErrorContains(t, err, text)
		must.Eq(t, tc.recoverable, structs.IsRecoverable(err))
		must.False(t, resp.Done)
		var hookErr *hookError
		must.True(t, errors.As(err, &hookErr))
		must.Eq(t, structs.TaskDriverFailure, hookErr.taskEvent.Type)
		must.Eq(t, err.Error(), hookErr.taskEvent.DriverError)
	}
}

// The address of an image can hold a password, also the one that a server redirects to.
func TestVMImageHook_NoAddressInTexts(t *testing.T) {
	ci.Parallel(t)
	for _, address := range []string{
		"https://images.example.com/debian.qcow2?token=pass%2Fword",
		"https://images.example.com/pass%2Fword/debian.qcow2",
		`https://images.example.com/x?token=begin and "pass%2Fword`,
		"https://images.example.com/?token=pass%2Fword",
	} {
		t.Run("", func(t *testing.T) {
			h, events := testImageHook(t, imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
				return &structs.VMImageSource{URL: address}, nil
			}}, func(ctx context.Context, r *drivers.ImageRequest) error {
				source, err := r.Source(ctx)
				must.NoError(t, err)
				r.Progress("loading " + source.URL + " now, 1/2")
				r.Progress("sent to https://other.example.com/?X-Signature=pass%2Fword.")
				u, err := url.Parse(source.URL)
				must.NoError(t, err)
				return fmt.Errorf("failed to load %s: %w", u.RequestURI(),
					&url.Error{Op: "Get", URL: u.String(), Err: errors.New("connection refused")})
			})
			_, err := imagePrestart(t.Context(), h)
			texts := append(events.texts(), err.Error(), fmt.Sprintf("%+v", errors.Unwrap(err)))
			for _, event := range append(events.all, err.(*hookError).taskEvent) {
				text, err := json.Marshal(event)
				must.NoError(t, err)
				texts = append(texts, string(text))
			}
			for _, text := range texts {
				must.StrNotContains(t, text, "pass%2Fword")
			}
			must.Eq(t, "loading <address> now, 1/2", texts[0])
			must.StrContains(t, err.Error(), "connection refused")
		})
	}
}

// imageAlloc is an allocation with one VM. Its task starts again after an error as often as
// said.
func imageAlloc(attempts int) *structs.Allocation {
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.RestartPolicy = &structs.RestartPolicy{Attempts: attempts, Interval: time.Hour, Delay: time.Millisecond, Mode: structs.RestartPolicyModeFail}
	task := tg.Tasks[0]
	task.Driver, task.Config = "vm", map[string]any{"run_for": "10m"}
	task.RestartPolicy, task.Services = tg.RestartPolicy, nil
	return alloc
}

// testImageConfig is for a task runner of an imageAlloc. The servers give each image.
func testImageConfig(t *testing.T, alloc *structs.Allocation) (*Config, func()) {
	conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
	conf.RPCClient = imageServer{}
	return conf, cleanup
}

func waitForTask(t *testing.T, tr *TaskRunner, what string, f func(*structs.TaskState) bool) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			if ts := tr.TaskState(); !f(ts) {
				return fmt.Errorf("%s: the task is %s with the events %v", what, ts.State, eventTypes(ts))
			}
			return nil
		}),
		wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond),
	))
}

func isRunning(ts *structs.TaskState) bool { return ts.State == structs.TaskStateRunning }

func eventTypes(ts *structs.TaskState) (out []string) {
	for _, event := range ts.Events {
		out = append(out, event.Type)
	}
	return out
}

// A task that is killed while its image loads ends as killed: it did not fail, and it does
// not try again. The load ends with it.
func TestVMImageHook_KillCancels(t *testing.T) {
	ci.Parallel(t)
	alloc := imageAlloc(3)
	conf, cleanup := testImageConfig(t, alloc)
	defer cleanup()
	loading, ended := make(chan struct{}), make(chan struct{})
	conf.DriverManager = imageDriverManager{conf.DriverManager, func(ctx context.Context, r *drivers.ImageRequest) error {
		r.Progress("loaded 10 %")
		r.Progress("loaded 20 %")
		close(loading)
		<-ctx.Done()
		close(ended)
		return fmt.Errorf("the load ended: %w", ctx.Err())
	}}
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	go tr.Run()
	<-loading
	must.NoError(t, tr.Kill(t.Context(), structs.NewTaskEvent(structs.TaskKilling)))
	<-ended

	state := tr.TaskState()
	must.Eq(t, structs.TaskStateDead, state.State)
	must.False(t, state.Failed)
	must.True(t, state.StartedAt.IsZero())
	types := eventTypes(state)
	for _, not := range []string{structs.TaskDriverFailure, structs.TaskHookFailed, structs.TaskRestarting, structs.TaskNotRestarting, structs.TaskStarted} {
		must.SliceNotContains(t, types, not)
	}
	must.True(t, slices.ContainsFunc(state.Events, func(e *structs.TaskEvent) bool { return e.DisplayMessage == "loaded 20 %" }))
}

// A driver that does not end its load holds up the kill of the task and the end of the
// client, and the log says so once.
func TestVMImageHook_WarnsOfLongEnd(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name  string
		kill  time.Duration // after the begin of the load
		load  time.Duration
		warns bool
	}{
		{"no kill", 3 * time.Hour, 2 * time.Hour, false},
		{"soon after the kill", time.Hour, time.Hour + 9*time.Second, false},
		{"long after the kill", time.Hour, 2 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _ := testImageHook(t, imageServer{}, func(context.Context, *drivers.ImageRequest) error {
					time.Sleep(tc.load)
					return nil
				})
				var log syncBuffer
				h.logger = hclog.New(&hclog.LoggerOptions{Output: &log, Level: hclog.Warn})
				ctx, cancel := context.WithTimeout(t.Context(), tc.kill)
				defer cancel()
				begin := time.Now()
				_, err := imagePrestart(ctx, h)
				must.NoError(t, err)
				must.Eq(t, tc.load, time.Since(begin))
				time.Sleep(time.Hour)
				lines := strings.Count(log.String(), "the driver has not ended the load of the image")
				must.Eq(t, map[bool]int{true: 1}[tc.warns], lines, must.Sprint(log.String()))
				if tc.warns {
					must.StrContains(t, log.String(), ": driver=exec waited=10s")
				}
			})
		})
	}
}

// Each start asks for the image, also if the host has it. A client that attaches to a VM that
// runs does not: that is no start, and what the servers answer must not end the VM.
func TestVMImageHook_EachRestart(t *testing.T) {
	ci.Parallel(t)
	alloc := imageAlloc(3)
	conf, cleanup := testImageConfig(t, alloc)
	defer cleanup()
	conf.StateDB = cstate.NewMemDB(conf.Logger)
	var loads, questions atomic.Int32
	var isBlocked atomic.Bool
	conf.RPCClient = imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
		questions.Add(1)
		if isBlocked.Load() {
			return nil, structs.NewErrRPCCoded(structs.VMImageBlockedCode, imageBlocked)
		}
		return &structs.VMImageSource{}, nil
	}}
	conf.DriverManager = imageDriverManager{conf.DriverManager, func(_ context.Context, r *drivers.ImageRequest) error {
		loads.Add(1)
		r.Progress("loading")
		r.Progress("loaded")
		return nil
	}}
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	go tr.Run()
	waitForTask(t, tr, "the first start", isRunning)
	must.Eq(t, 1, loads.Load())
	must.Eq(t, []string{structs.TaskReceived, structs.TaskSetup, structs.TaskDriverMessage, structs.TaskStarted}, eventTypes(tr.TaskState()))
	must.Eq(t, "loaded", tr.TaskState().Events[2].DisplayMessage)
	must.NoError(t, tr.Restart(t.Context(), structs.NewTaskEvent(structs.TaskRestartSignal), false))
	waitForTask(t, tr, "the restart", func(ts *structs.TaskState) bool { return isRunning(ts) && ts.Restarts == 1 })
	must.Eq(t, 2, loads.Load())
	tr.Shutdown()

	tr, err = NewTaskRunner(conf)
	must.NoError(t, err)
	must.NoError(t, tr.Restore())
	must.True(t, tr.IsRunning())
	go tr.Run()
	defer func() { _ = tr.Kill(context.Background(), structs.NewTaskEvent("cleanup")) }()
	// The next restart is after all hooks of the attach
	waitForTask(t, tr, "the attach", isRunning)
	must.NoError(t, tr.Restart(t.Context(), structs.NewTaskEvent(structs.TaskRestartSignal), false))
	waitForTask(t, tr, "the restart after the attach", func(ts *structs.TaskState) bool { return isRunning(ts) && ts.Restarts == 2 })
	must.Eq(t, 3, loads.Load())
	must.Eq(t, 3, questions.Load())

	// The image is blocked while the VM runs. The VM goes on, and does not start again.
	isBlocked.Store(true)
	must.NoError(t, tr.Restart(t.Context(), structs.NewTaskEvent(structs.TaskRestartSignal), false))
	waitForTask(t, tr, "the end", func(ts *structs.TaskState) bool { return ts.State == structs.TaskStateDead && ts.Failed })
	must.Eq(t, 3, loads.Load())
	must.Eq(t, 4, questions.Load())
	must.True(t, slices.ContainsFunc(tr.TaskState().Events, func(e *structs.TaskEvent) bool {
		return e.Type == structs.TaskDriverFailure && strings.Contains(e.DisplayMessage, imageBlocked)
	}))
}

// A client that ends while the image loads leaves a task that waits for its start, and the
// next client loads the image again.
func TestVMImageHook_ClientRestart(t *testing.T) {
	ci.Parallel(t)
	alloc := imageAlloc(0) // an error would be the end
	conf, cleanup := testImageConfig(t, alloc)
	defer cleanup()
	db := cstate.NewMemDB(conf.Logger)
	conf.StateDB = db
	loading := make(chan struct{})
	manager := conf.DriverManager
	conf.DriverManager = imageDriverManager{manager, func(ctx context.Context, _ *drivers.ImageRequest) error {
		close(loading)
		<-ctx.Done()
		return ctx.Err()
	}}
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	go tr.Run()
	<-loading
	tr.Shutdown()
	_, state, err := db.GetTaskRunnerState(alloc.ID, conf.Task.Name)
	must.NoError(t, err)
	must.Eq(t, structs.TaskStatePending, state.State)
	must.False(t, state.Failed)
	must.SliceNotContains(t, eventTypes(state), structs.TaskRestarting)

	conf.DriverManager = imageDriverManager{manager, func(context.Context, *drivers.ImageRequest) error { return nil }}
	tr, err = NewTaskRunner(conf)
	must.NoError(t, err)
	must.NoError(t, tr.Restore())
	go tr.Run()
	defer func() { _ = tr.Kill(context.Background(), structs.NewTaskEvent("cleanup")) }()
	// On Windows the task ends at once, because its log pipe has another name now
	waitForTask(t, tr, "the start", func(ts *structs.TaskState) bool {
		return slices.Contains(eventTypes(ts), structs.TaskStarted)
	})
}

// While no server answers, the start waits and no attempt of the restart policy is used, also
// if the policy has none. What the servers refuse is the end at once. Nothing that a client
// writes down has the address of the image.
func TestVMImageHook_RestartPolicy(t *testing.T) {
	ci.Parallel(t)
	const address = "https://images.example.com/x?token=password"
	for _, tc := range []struct {
		name    string
		answers []error // the last one stays
		starts  bool
	}{
		{"no leader for a while", []error{structs.ErrNoLeader, structs.ErrNotReadyForConsistentReads, nil}, true},
		{"blocked", []error{structs.NewErrRPCCoded(structs.VMImageBlockedCode, imageBlocked)}, false},
		{"another image", []error{structs.NewErrRPCCoded(http.StatusNotFound, imageChanged)}, false},
		{"no right to the source", []error{structs.NewErrRPCCoded(structs.VMImageNoSourceCode, "not for this namespace")}, false},
	} {
		for _, mode := range []string{structs.RestartPolicyModeFail, structs.RestartPolicyModeDelay} {
			t.Run(tc.name+", mode "+mode, func(t *testing.T) {
				alloc := imageAlloc(map[bool]int{false: 3}[tc.starts])
				alloc.Job.TaskGroups[0].RestartPolicy.Mode = mode
				conf, cleanup := testImageConfig(t, alloc)
				defer cleanup()
				var log syncBuffer
				conf.Logger = hclog.New(&hclog.LoggerOptions{Level: hclog.Trace, Output: &log})
				db := cstate.NewMemDB(conf.Logger)
				conf.StateDB = db
				var questions atomic.Int32
				conf.DriverManager = imageDriverManager{conf.DriverManager, func(ctx context.Context, r *drivers.ImageRequest) error {
					r.Progress("loading " + address)
					_, err := r.Source(ctx)
					if err != nil {
						return fmt.Errorf("%s: %w", address, err)
					}
					return nil
				}}
				conf.RPCClient = imageServer{func(*structs.VMImageSourceRequest) (*structs.VMImageSource, error) {
					i := int(questions.Add(1)) - 1
					return &structs.VMImageSource{URL: address}, tc.answers[min(i, len(tc.answers)-1)]
				}}
				tr, err := NewTaskRunner(conf)
				must.NoError(t, err)
				go tr.Run()
				defer func() { _ = tr.Kill(context.Background(), structs.NewTaskEvent("cleanup")) }()
				waitForTask(t, tr, "the end", func(ts *structs.TaskState) bool {
					return tc.starts && isRunning(ts) || !tc.starts && ts.State == structs.TaskStateDead && ts.Failed
				})
				must.Eq(t, len(tc.answers), int(questions.Load()))
				must.Eq(t, 0, tr.TaskState().Restarts)

				local, state, err := db.GetTaskRunnerState(alloc.ID, conf.Task.Name)
				must.NoError(t, err)
				for _, v := range []any{local, state, tr.TaskState()} {
					text, err := json.Marshal(v)
					must.NoError(t, err)
					must.StrNotContains(t, string(text), "password")
				}
				if tc.starts {
					must.StrContains(t, log.String(), "loading <address>") // the test reads the right log
				}
				must.StrNotContains(t, log.String(), "password")
			})
		}
	}
}

// The task keeps its last events only. A long load does not push out why the task started
// again.
func TestTaskRunner_replaceEvent(t *testing.T) {
	ci.Parallel(t)
	alloc := imageAlloc(0)
	conf, cleanup := testImageConfig(t, alloc)
	defer cleanup()
	conf.DriverManager = imageDriverManager{Manager: conf.DriverManager}
	db := cstate.NewMemDB(conf.Logger)
	conf.StateDB = db
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)

	texts := func(ts *structs.TaskState) (out []string) {
		for _, event := range ts.Events[1:] { // Received
			out = append(out, event.DisplayMessage)
		}
		return out
	}
	var last *structs.TaskEvent
	progress := func(text string) {
		event := structs.NewTaskEvent(structs.TaskDriverMessage).SetDriverMessage(text)
		tr.replaceEvent(last, event)
		last = event
	}
	for i := range 3 * defaultMaxEvents {
		before := tr.TaskState()
		progress(fmt.Sprint(i))
		must.Eq(t, []string{fmt.Sprint(i)}, texts(tr.TaskState()))
		if i > 0 {
			must.Eq(t, []string{fmt.Sprint(i - 1)}, texts(before)) // a copy does not change
		}
	}
	tr.EmitEvent(structs.NewTaskEvent(structs.TaskSetup).SetMessage("other"))
	progress("next") // the earlier one is not the last event any more, and stays
	want := []string{fmt.Sprint(3*defaultMaxEvents - 1), "other", "next"}
	must.Eq(t, want, texts(tr.TaskState()))
	_, stored, err := db.GetTaskRunnerState(alloc.ID, conf.Task.Name)
	must.NoError(t, err)
	must.Eq(t, want, texts(stored))
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Clone(b.buf.String())
}
