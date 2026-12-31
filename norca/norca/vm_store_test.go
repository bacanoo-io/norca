// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/resourcespec"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/objectschema"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

const (
	testVMStoreRef    = "vm.norca.io/VMStore"
	testVMImageDigest = "sha256:0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"
)

// vmStoreTestServer starts a server with ACLs that knows the built-in kinds.
func vmStoreTestServer(t *testing.T) (*certTest, func()) {
	t.Helper()
	s, root, cleanup := TestACLServer(t, nil)
	testutil.WaitForLeader(t, s.RPC)
	waitOperatorKinds(t, s)
	return &certTest{t: t, s: s, token: root.SecretID}, cleanup
}

// vmStoreSpec is the spec of a source with the image "debian-13".
func vmStoreSpec(change func(spec map[string]any)) map[string]any {
	spec := map[string]any{
		"use":  "images",
		"type": "https",
		"image": map[string]any{
			"debian-13": map[string]any{
				"url":      "https://images.example.com/debian-13.qcow2",
				"checksum": testVMImageDigest,
			},
		},
	}
	if change != nil {
		change(spec)
	}
	return spec
}

func vmStoreObject(name string, change func(spec map[string]any)) *structs.CustomObject {
	return &structs.CustomObject{Group: structs.VMGroup, Kind: structs.VMStoreKind, Name: name, Spec: vmStoreSpec(change)}
}

func (c *certTest) vmStore(name string) *structs.CustomObject {
	c.t.Helper()
	obj, err := c.s.State().CustomObjectByName(nil, structs.VMGroup, structs.VMStoreKind, "", name)
	must.NoError(c.t, err)
	return obj
}

// A token without a rule for the kind in the namespace "*" cannot write, and
// one with "read" cannot either. It learns nothing: the answer is the same
// for a source that is there and for one that is not.
func TestVMStore_OnlyWithTheRightOfTheCluster(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()

	_, err := c.applyObject(vmStoreObject("company", nil))
	must.NoError(t, err)
	before := c.vmStore("company")
	must.Eq(t, "", before.Namespace)

	token := func(index uint64, rules string) *certTest {
		t.Helper()
		return c.as(mock.CreatePolicyAndToken(t, c.s.State(), index, fmt.Sprintf("vm-%d", index), rules))
	}
	inNamespace := token(1001, `namespace "default" {
  policy = "write"
  object "vm.norca.io/VMStore" { capabilities = ["read", "write", "write-status", "write-events", "manage-finalizers"] }
}`)
	reader := token(1003, `namespace "*" { object "vm.norca.io/VMStore" { capabilities = ["read"] } }`)
	otherKind := token(1005, `namespace "*" {
  policy = "write"
  object "norca.io/Tenant" { capabilities = ["read", "write"] }
}`)
	operator := token(1007, `operator { policy = "write" }`)
	writer := token(1009, `namespace "*" { object "vm.norca.io/VMStore" { capabilities = ["read", "write"] } }`)

	apply := func(as *certTest, name string, dryRun bool) error {
		var resp structs.CustomObjectWriteResponse
		return c.s.RPC("CustomObject.Apply", &structs.CustomObjectApplyRequest{
			Object: vmStoreObject(name, func(spec map[string]any) { spec["default"] = true }), DryRun: dryRun, WriteRequest: as.write("default"),
		}, &resp)
	}
	for who, as := range map[string]*certTest{
		"right in a namespace": inNamespace, "read": reader, "another kind": otherKind, "operator": operator,
	} {
		for _, name := range []string{"company", "missing"} {
			what := must.Sprintf("%s, source %q", who, name)
			must.EqError(t, apply(as, name, false), structs.ErrPermissionDenied.Error(), what)
			must.EqError(t, apply(as, name, true), structs.ErrPermissionDenied.Error(), what)
			_, err := as.deleteReply(structs.VMGroup, structs.VMStoreKind, name, "", false)
			must.EqError(t, err, structs.ErrPermissionDenied.Error(), what)
		}
	}
	for who, as := range map[string]*certTest{
		"right in a namespace": inNamespace, "another kind": otherKind, "operator": operator,
	} {
		for _, name := range []string{"company", "missing"} {
			var got structs.SingleCustomObjectResponse
			err := c.s.RPC("CustomObject.GetCustomObject", &structs.CustomObjectSpecificRequest{
				Group: structs.VMGroup, Kind: structs.VMStoreKind, Name: name, QueryOptions: as.query("default"),
			}, &got)
			must.EqError(t, err, structs.ErrPermissionDenied.Error(), must.Sprintf("%s, source %q", who, name))
		}
		var list structs.CustomObjectListResponse
		err := c.s.RPC("CustomObject.List", &structs.CustomObjectListRequest{
			Group: structs.VMGroup, Kind: structs.VMStoreKind, QueryOptions: as.query("default"),
		}, &list)
		must.EqError(t, err, structs.ErrPermissionDenied.Error(), must.Sprint(who))
	}
	must.Eq(t, before, c.vmStore("company"))
	must.Nil(t, c.vmStore("missing"))

	must.NoError(t, apply(writer, "company", false))
	must.NoError(t, apply(writer, "company", true))
	must.Eq(t, any(true), c.vmStore("company").Spec["default"])
	_, err = writer.deleteReply(structs.VMGroup, structs.VMStoreKind, "company", "", false)
	must.NoError(t, err)
	must.Nil(t, c.vmStore("company"))
}

// The second object with default = true is refused, also when both are
// written at the same time.
func TestVMStore_OneDefault(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()

	isDefault := func(spec map[string]any) { spec["default"] = true }
	_, err := c.applyObject(vmStoreObject("public", isDefault))
	must.NoError(t, err)
	_, err = c.applyObject(vmStoreObject("company", isDefault))
	must.Eq(t, 409, errCode(t, err))
	must.ErrorContains(t, err, `the VMStore "public" is the default source already`)
	must.Nil(t, c.vmStore("company"))

	// The default source itself can be written again, and others beside it.
	_, err = c.applyObject(vmStoreObject("public", func(spec map[string]any) {
		isDefault(spec)
		spec["namespaces"] = []any{"prod"}
	}))
	must.NoError(t, err)
	_, err = c.applyObject(vmStoreObject("company", nil))
	must.NoError(t, err)

	// Another one becomes the default source after the first is none.
	_, err = c.applyObject(vmStoreObject("public", nil))
	must.NoError(t, err)

	const writers = 8
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() { _, errs[i] = c.applyObject(vmStoreObject(fmt.Sprintf("many-%d", i), isDefault)) })
	}
	wg.Wait()
	written := 0
	for _, err := range errs {
		if err == nil {
			written++
			continue
		}
		must.ErrorContains(t, err, "is the default source already")
	}
	must.Eq(t, 1, written)
}

// The lock for the default source is for the one who may write a source. Only
// a write that can make a default source waits for it, and what changed about
// the rights while it waited counts.
func TestVMStore_LockAfterTheRights(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()

	const rules = `namespace "*" { object "vm.norca.io/VMStore" { capabilities = ["read", "write"] } }`
	inNamespace := c.as(mock.CreatePolicyAndToken(t, c.s.State(), 1001, "team", `namespace "default" {
  object "vm.norca.io/VMStore" { capabilities = ["read", "write"] }
}`))
	weakened := c.as(mock.CreatePolicyAndToken(t, c.s.State(), 1003, "weakened", rules))
	deletedToken := mock.CreatePolicyAndToken(t, c.s.State(), 1005, "deleted", rules)
	deleted := c.as(deletedToken)

	apply := func(as *certTest, name string, isDefault, dryRun bool) error {
		var resp structs.CustomObjectWriteResponse
		return c.s.RPC("CustomObject.Apply", &structs.CustomObjectApplyRequest{
			Object: vmStoreObject(name, func(spec map[string]any) { spec["default"] = isDefault }), DryRun: dryRun, WriteRequest: as.write("default"),
		}, &resp)
	}

	c.s.vmStoreLock.Lock()
	unlock := sync.OnceFunc(c.s.vmStoreLock.Unlock)
	defer unlock()

	type result struct {
		who string
		err error
	}
	results := make(chan result, 2)

	// None of these waits: the test holds the lock.
	withoutLock := func(as *certTest, isDefault, dryRun bool) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- apply(as, "company", isDefault, dryRun) }()
		select {
		case err := <-done:
			return err
		case <-time.After(30 * time.Second):
			t.Fatal("the write waits for the lock")
			return nil
		}
	}
	must.EqError(t, withoutLock(inNamespace, true, false), structs.ErrPermissionDenied.Error())
	must.NoError(t, withoutLock(c, true, true))
	must.NoError(t, withoutLock(c, false, false))

	for who, as := range map[string]*certTest{"weakened": weakened, "deleted": deleted} {
		go func() { results <- result{who, apply(as, who, true, false)} }()
	}
	// Both have passed the first check of their rights when they wait.
	testutil.WaitForResultUntil(30*time.Second, func() (bool, error) {
		var profile strings.Builder
		if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
			return false, err
		}
		// Each part has "<count> @ <addresses>" and the frames of the stack.
		waiting := 0
		for part := range strings.SplitSeq(profile.String(), "\n\n") {
			if !strings.Contains(part, "TestVMStore_LockAfterTheRights.func") || !strings.Contains(part, "sync.(*Mutex).Lock") {
				continue
			}
			for line := range strings.Lines(part) {
				if count, _, found := strings.Cut(line, " @ "); found {
					n, err := strconv.Atoi(count)
					if err != nil {
						return false, err
					}
					waiting += n
				}
			}
		}
		return waiting == 2, fmt.Errorf("%d writes wait for the lock, not 2", waiting)
	}, func(err error) { must.NoError(t, err) })

	mock.CreatePolicy(t, c.s.State(), 1100, "weakened", `namespace "*" { object "vm.norca.io/VMStore" { capabilities = ["read"] } }`)
	must.NoError(t, c.s.State().DeleteACLTokens(structs.MsgTypeTestSetup, 1101, []string{deletedToken.AccessorID}))
	unlock()
	for range 2 {
		got := <-results
		must.EqError(t, got.err, structs.ErrPermissionDenied.Error(), must.Sprint(got.who))
		must.Nil(t, c.vmStore(got.who))
	}
	must.NoError(t, apply(c, "company", true, false))
}

// What phase 1 does not have is refused with 400, and so is every image that
// could not be loaded.
func TestVMStore_OnlyWhatPhaseOneHas(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()

	image := func(change func(img map[string]any)) func(map[string]any) {
		return func(spec map[string]any) { change(spec["image"].(map[string]any)["debian-13"].(map[string]any)) }
	}
	for _, tt := range []struct {
		name   string
		change func(map[string]any)
		want   string
	}{
		{"use backups", func(s map[string]any) { s["use"] = "backups" }, "use is not supported"},
		{"type s3", func(s map[string]any) { s["type"] = "s3" }, "type is not supported"},
		{"no use", func(s map[string]any) { delete(s, "use") }, "use"},
		{"no type", func(s map[string]any) { delete(s, "type") }, "type"},
		{"key of a later phase", func(s map[string]any) { s["secret_path"] = "vm/images" }, "a key is unknown"},
		{"key in capitals", func(s map[string]any) { s["Default"] = true }, "Default"},
		{"default is a text", func(s map[string]any) { s["default"] = "true" }, "default"},
		{"no image", func(s map[string]any) { delete(s, "image") }, "image"},
		{"image name is an address", func(s map[string]any) { s["image"] = map[string]any{"https://h/": map[string]any{}} }, "name of an image"},
		{"fragment", image(func(i map[string]any) { i["url"] = "https://images.example.com/d#part" }), `image "debian-13"`},
		{"image is null", func(s map[string]any) { s["image"] = map[string]any{"debian-13": nil} }, "debian-13"},
		{"no image and an empty list of blocked ones", func(s map[string]any) { delete(s, "image"); s["blocked"] = []any{} }, "neither image nor blocked"},
		{"blocked is a text", func(s map[string]any) { s["blocked"] = testVMImageDigest }, "blocked"},
		{"blocked has a name", func(s map[string]any) { s["blocked"] = []any{testVMImageDigest, "debian-13"} }, "entry 2"},
		{"blocked has null", func(s map[string]any) { s["blocked"] = []any{nil} }, "entry 1"},
		{"blocked has one twice", func(s map[string]any) { s["blocked"] = []any{testVMImageDigest, testVMImageDigest} }, "entry 2 is the same as entry 1"},
		{"empty list of namespaces", func(s map[string]any) { s["namespaces"] = []any{} }, "leave it out to open the source to every namespace"},
		{"namespaces is null", func(s map[string]any) { s["namespaces"] = nil }, "namespaces"},
		{"namespace with a glob", func(s map[string]any) { s["namespaces"] = []any{"*"} }, "namespace"},
		{"key of an image", image(func(i map[string]any) { i["insecure"] = true }), "a key is unknown"},
		{"http", image(func(i map[string]any) { i["url"] = "http://images.example.com/d" }), `image "debian-13"`},
		{"checksum", image(func(i map[string]any) { i["checksum"] = "sha256:0a" }), `image "debian-13"`},
		{"format", image(func(i map[string]any) { i["format"] = "vmdk" }), `image "debian-13"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.applyObject(vmStoreObject("company", tt.change))
			must.Error(t, err)
			must.Eq(t, 400, errCode(t, err))
			must.ErrorContains(t, err, tt.want)
			must.Nil(t, c.vmStore("company"))
		})
	}
}

// Somebody can write an address with a password into any place of the spec.
// Wherever it is, no error repeats it, no log, and no status of a release,
// which more people read than may read a source.
func TestVMStore_NoPasswordInErrors(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	c, cleanup := newReleaseTestClientConfig(t, func(c *Config) {
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Trace, Output: logs})
	})
	defer cleanup()
	waitOperatorKinds(t, c.srv)

	const password = "s3cret"
	texts := []string{
		"https://user:" + password + "@images.example.com/debian-13.qcow2",
		"HTTPS://" + password + "@images.example.com",
		"https://images.example.com/debian-13.qcow2#" + password,
		"https://images.example.com:" + password + "/debian-13.qcow2",
		"user:" + password + "@images.example.com",
		"/" + password + "~0~1%2F\n\"",
	}

	// places puts the text into each place of a right spec where a text can
	// be: as a value, and as a key.
	places := map[string]func(spec map[string]any, text string){
		"unknown key": func(spec map[string]any, text string) { spec[text] = text },
	}
	spellings := func(key string) []string {
		return []string{key, strings.ToUpper(key), strings.ToUpper(key[:1]) + key[1:]}
	}
	// The forms of a value: the text itself, and in a list and an object, as
	// whoever mixes up the keys writes it.
	forms := map[string]func(text string) any{
		"text":             func(text string) any { return text },
		"list":             func(text string) any { return []any{text} },
		"key":              func(text string) any { return map[string]any{text: text} },
		"key of an object": func(text string) any { return map[string]any{text: map[string]any{text: text}} },
		"key with null":    func(text string) any { return map[string]any{text: nil} },
		"key of an image":  func(text string) any { return map[string]any{"debian-13": map[string]any{text: text}} },
	}
	for form, value := range forms {
		for _, key := range []string{"use", "type", "namespaces", "default", "image", "blocked"} {
			for _, spelled := range spellings(key) {
				places[spelled+", "+form] = func(spec map[string]any, text string) { spec[spelled] = value(text) }
				places["only "+spelled+", "+form] = func(spec map[string]any, text string) {
					delete(spec, key)
					spec[spelled] = value(text)
				}
			}
		}
		for _, key := range []string{"url", "checksum", "format"} {
			for _, spelled := range spellings(key) {
				places["image, "+spelled+", "+form] = func(spec map[string]any, text string) {
					image := spec["image"].(map[string]any)["debian-13"].(map[string]any)
					delete(image, key)
					image[spelled] = value(text)
				}
			}
		}
	}
	places["name of a right image"] = func(spec map[string]any, text string) {
		images := spec["image"].(map[string]any)
		images[text] = images["debian-13"]
	}

	object := func(place func(map[string]any, string), text string) *structs.CustomObject {
		return vmStoreObject("company", func(spec map[string]any) { place(spec, text) })
	}
	apply := func(obj *structs.CustomObject, dryRun bool) error {
		var resp structs.CustomObjectWriteResponse
		return c.srv.RPC("CustomObject.Apply", &structs.CustomObjectApplyRequest{
			Object: obj, DryRun: dryRun, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
		}, &resp)
	}
	for name, place := range places {
		for _, text := range texts {
			what := must.Sprintf("%s: %s", name, text)
			for _, dryRun := range []bool{true, false} {
				err := apply(object(place, text), dryRun)
				must.Error(t, err, what)
				must.StrNotContains(t, err.Error(), password, what)
			}
		}
	}

	// A release keeps the error of an object in its status.
	for _, name := range []string{"unknown key", "use, text", "Image, key", "image, format, text", "name of a right image"} {
		must.MapContainsKey(t, places, name)
		resource := &structs.ReleaseResource{Type: structs.ReleaseResourceObject, Object: object(places[name], texts[0])}
		_, err := c.kvApply(c.token, "images", false, resource)
		must.Error(t, err, must.Sprint(name))
		must.StrNotContains(t, err.Error(), password, must.Sprint(name))
		release := c.get("default", "images")
		must.NotNil(t, release)
		status, err := json.Marshal(release.Status)
		must.NoError(t, err)
		must.StrContains(t, string(status), "invalid VMStore", must.Sprint(name))
		must.StrNotContains(t, string(status), password, must.Sprint(name))
	}

	must.StrContains(t, logs.String(), "server")
	for line := range strings.Lines(logs.String()) {
		must.StrNotContains(t, line, password)
	}
}

// The object of the design comes through the HCL parser: its labeled blocks
// are a map by the name of the image.
func TestVMStore_FromHCL(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()

	parsed, err := resourcespec.ParseCustomObject("company.hcl", []byte(`
kind = "vm.norca.io/VMStore"
name = "company"

spec {
  use        = "images"
  type       = "https"
  namespaces = ["prod", "ci"]
  default    = true

  image "debian-13" {
    url      = "https://images.example.com/debian-13.qcow2"
    checksum = "`+testVMImageDigest+`"
  }

  image "alpine" {
    url      = "https://images.example.com/alpine.img"
    checksum = "`+testVMImageDigest+`"
    format   = "raw"
  }
}
`), false)
	must.NoError(t, err)
	_, err = c.applyObject(&structs.CustomObject{Group: parsed.Group, Kind: parsed.Kind, Name: parsed.Name, Spec: parsed.Spec})
	must.NoError(t, err)

	spec := &structs.VMStoreSpec{}
	must.NoError(t, structs.DecodeObjectPart(c.vmStore("company").Spec, spec))
	must.Eq(t, &structs.VMStoreSpec{
		Use:        "images",
		Type:       "https",
		Namespaces: []string{"prod", "ci"},
		Default:    true,
		Image: map[string]*structs.VMStoreImage{
			"debian-13": {URL: "https://images.example.com/debian-13.qcow2", Checksum: testVMImageDigest, Format: "qcow2"},
			"alpine":    {URL: "https://images.example.com/alpine.img", Checksum: testVMImageDigest, Format: "raw"},
		},
	}, spec)

	// The typed form is a spec as well.
	encoded, err := structs.EncodeObjectPart(&structs.VMStoreSpec{Use: "images", Type: "https",
		Image: map[string]*structs.VMStoreImage{"debian-13": {URL: "https://images.example.com/d", Checksum: testVMImageDigest}}})
	must.NoError(t, err)
	_, err = c.applyObject(&structs.CustomObject{Group: structs.VMGroup, Kind: structs.VMStoreKind, Name: "typed", Spec: encoded})
	must.NoError(t, err)
}

// The kind cannot be changed or deleted by the kind API, and the status is
// written by nobody.
func TestVMStore_KindIsBuiltIn(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()

	kind, err := c.s.State().ObjectKindByName(nil, structs.VMGroup, structs.VMStoreKind)
	must.NoError(t, err)
	must.False(t, kind.Namespaced)

	// Whoever checks a file with the schema alone sees the empty list too.
	schema, err := objectschema.Compile(kind.Group, kind.Kind, kind.Schema)
	must.NoError(t, err)
	must.NoError(t, schema.Validate(map[string]any{"spec": vmStoreSpec(nil)}))
	must.ErrorContains(t, schema.Validate(map[string]any{
		"spec": vmStoreSpec(func(spec map[string]any) { spec["namespaces"] = []any{} }),
	}), "namespaces")

	changed := kind.Copy()
	changed.Schema = `{"type": "object"}`
	var upserted structs.ObjectKindUpsertResponse
	err = c.s.RPC("ObjectKind.UpsertObjectKind", &structs.ObjectKindUpsertRequest{ObjectKind: changed, WriteRequest: c.write("")}, &upserted)
	must.Eq(t, 400, errCode(t, err))
	var deleted structs.GenericResponse
	err = c.s.RPC("ObjectKind.DeleteObjectKind", &structs.ObjectKindDeleteRequest{
		Group: structs.VMGroup, Kind: structs.VMStoreKind, WriteRequest: c.write(""),
	}, &deleted)
	must.Eq(t, 400, errCode(t, err))
	after, err := c.s.State().ObjectKindByName(nil, structs.VMGroup, structs.VMStoreKind)
	must.NoError(t, err)
	must.Eq(t, kind, after)

	_, err = c.applyObject(vmStoreObject("company", nil))
	must.NoError(t, err)
	for _, status := range []map[string]any{nil, {}, {"phase": "Ready"}} {
		var resp structs.CustomObjectWriteResponse
		err = c.s.RPC("CustomObject.UpdateStatus", &structs.CustomObjectStatusRequest{
			Group: structs.VMGroup, Kind: structs.VMStoreKind, Name: "company", Status: status, WriteRequest: c.write(""),
		}, &resp)
		must.Eq(t, 403, errCode(t, err))
	}
	must.Nil(t, c.vmStore("company").Status)
}

// A write and a deletion give an object event to a subscriber.
func TestVMStore_PublishesEvents(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()

	broker, err := c.s.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{structs.TopicCustomObject: {testVMStoreRef + "/company"}},
	})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	_, err = c.applyObject(vmStoreObject("company", nil))
	must.NoError(t, err)
	_, err = c.deleteReply(structs.VMGroup, structs.VMStoreKind, "company", "", false)
	must.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for _, want := range []string{structs.TypeCustomObjectUpserted, structs.TypeCustomObjectDeleted} {
		events, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprint(want))
		must.Len(t, 1, events.Events)
		must.Eq(t, want, events.Events[0].Type)
		must.Eq(t, testVMStoreRef+"/company", events.Events[0].Key)
	}
}

// The deletion of an object takes its dependents with it, with the rights of
// the servers. A source of images goes that way only for somebody who may
// delete the source itself.
func TestVMStore_AsADependent(t *testing.T) {
	ci.Parallel(t)
	c, _, _, cleanup := dependentsTestServer(t)
	defer cleanup()

	must.NoError(t, c.applyOwned(testOwnerGroup, testOwnerKind, "shop", map[string]any{}))
	company := vmStoreObject("company", nil)
	company.Owners = []*structs.ObjectOwnerReference{{
		Kind: structs.ObjectKindRef(testOwnerGroup, testOwnerKind), Namespace: "default", Name: "shop",
	}}
	_, err := c.applyObject(company)
	must.NoError(t, err)

	inNamespace := c.as(mock.CreatePolicyAndToken(t, c.s.State(), 1001, "databases", `namespace "default" {
  object "example.com/Database" { capabilities = ["read", "write"] }
}`))
	administrator := c.as(mock.CreatePolicyAndToken(t, c.s.State(), 1003, "administrator", `namespace "default" {
  object "example.com/Database" { capabilities = ["read", "write"] }
}
namespace "*" {
  object "vm.norca.io/VMStore" { capabilities = ["read", "write"] }
}`))
	for _, mode := range []string{structs.ObjectPropagationBackground, structs.ObjectPropagationForeground} {
		err = inNamespace.deleteWith(testOwnerGroup, testOwnerKind, "shop", mode)
		must.Eq(t, 403, errCode(t, err), must.Sprint(mode))
		must.StrNotContains(t, err.Error(), "company")
	}
	must.False(t, c.vmStore("company").Deleting())

	approved, err := administrator.deleteReply(testOwnerGroup, testOwnerKind, "shop", structs.ObjectPropagationForeground, true)
	must.NoError(t, err)
	must.Eq(t, []string{c.vmStore("company").ID}, approved.Object.DeletionApproved)

	// Naming a source as the owner needs the right on it, and does not tell
	// whether it is there.
	for _, name := range []string{"company", "missing"} {
		err = inNamespace.applyOwned(testOwnerGroup, testOwnerKind, "blog", map[string]any{},
			&structs.ObjectOwnerReference{Kind: testVMStoreRef, Name: name})
		must.Eq(t, 403, errCode(t, err))
		must.EqError(t, err, errObjectOwnerAccess(testVMStoreRef, "", name).Error())
	}
}

// A release of Rigger, which GitOps applies too, writes a source with the
// rights of the one who applies it, and with the checks of the object API.
func TestVMStore_FromARelease(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	waitOperatorKinds(t, c.srv)
	stored := func(name string) *structs.CustomObject {
		t.Helper()
		obj, err := c.srv.State().CustomObjectByName(nil, structs.VMGroup, structs.VMStoreKind, "", name)
		must.NoError(t, err)
		return obj
	}
	resource := func(namespace, name string, change func(map[string]any)) *structs.ReleaseResource {
		obj := vmStoreObject(name, change)
		obj.Namespace = namespace
		return &structs.ReleaseResource{Type: structs.ReleaseResourceObject, Object: obj}
	}

	const release = `object "rigger.norca.io/Release" { capabilities = ["read", "write"] }`
	inNamespace := mock.CreatePolicyAndToken(t, c.srv.State(), 1001, "team", `namespace "default" {
  `+release+`
  object "vm.norca.io/VMStore" { capabilities = ["read", "write"] }
}`)
	administrator := mock.CreatePolicyAndToken(t, c.srv.State(), 1003, "administrator", `namespace "default" { `+release+` }
namespace "*" { object "vm.norca.io/VMStore" { capabilities = ["read", "write"] } }`)

	// A namespace in the object, which the kind does not have, changes
	// nothing.
	for _, namespace := range []string{"", "default"} {
		_, err := c.kvApply(inNamespace.SecretID, "images", false, resource(namespace, "company", nil))
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error(), must.Sprintf("namespace %q", namespace))
		must.Nil(t, stored("company"))
	}

	_, err := c.kvApply(administrator.SecretID, "images", false, resource("", "company", func(spec map[string]any) { spec["default"] = true }))
	must.NoError(t, err)
	must.NotNil(t, stored("company"))
	_, err = c.kvApply(administrator.SecretID, "blocked", false, resource("", "security", func(spec map[string]any) {
		setBlocked(testVMImageDigest)(spec)
	}))
	must.NoError(t, err)
	must.StrContains(t, strings.Join(c.get("default", "blocked").Status.LastOperation.Warnings, "\n"), "because they are blocked: debian-13")
	_, err = c.kvApply(administrator.SecretID, "more", false, resource("", "public", func(spec map[string]any) { spec["default"] = true }))
	must.ErrorContains(t, err, `the VMStore "company" is the default source already`)
	must.Nil(t, stored("public"))

	// A release writes its objects one by one, so another source becomes the
	// default one in two steps. The error says so.
	version := func(companyDefault, archiveDefault bool) error {
		_, err := c.kvApply(administrator.SecretID, "images", false,
			resource("", "company", func(spec map[string]any) { spec["default"] = companyDefault }),
			resource("", "archive", func(spec map[string]any) { spec["default"] = archiveDefault }))
		return err
	}
	must.ErrorContains(t, version(false, true), "take default = true away from it first, in a change of its own")
	must.Eq(t, any(true), stored("company").Spec["default"])
	must.NoError(t, version(false, false))
	must.NoError(t, version(false, true))
	must.Eq(t, any(true), stored("archive").Spec["default"])
}

// A restore of single objects writes a source with the rights of the one who
// restores it, and with the checks of the object API.
func TestVMStore_FromABackup(t *testing.T) {
	ci.Parallel(t)

	s3 := s3fake.New()
	defer s3.Close()
	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.Backup = testBackupConfig(s3, identity, false)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForKeyring(t, s)
	waitOperatorKinds(t, s)
	c := &certTest{t: t, s: s, token: root.SecretID}

	_, err = c.applyObject(vmStoreObject("company", func(spec map[string]any) { spec["default"] = true }))
	must.NoError(t, err)
	var saved structs.BackupSaveResponse
	must.NoError(t, s.RPC("Backup.Save", &structs.BackupSaveRequest{WriteRequest: c.write("")}, &saved))
	_, err = c.deleteReply(structs.VMGroup, structs.VMStoreKind, "company", "", false)
	must.NoError(t, err)

	restore := func(as *certTest, dryRun bool) *structs.BackupRestoreItemResult {
		t.Helper()
		var resp structs.BackupRestoreResponse
		must.NoError(t, s.RPC("Backup.Restore", &structs.BackupRestoreRequest{
			ID: saved.ID, AgeIdentity: identity.String(), DryRun: dryRun,
			Items: []*structs.BackupRestoreItem{{
				Type: structs.BackupRestoreItemCustomObject, Namespace: "default", ID: testVMStoreRef + "/company",
			}},
			WriteRequest: as.write(""),
		}, &resp))
		must.Len(t, 1, resp.Results)
		return resp.Results[0]
	}

	inNamespace := c.as(mock.CreatePolicyAndToken(t, s.State(), 1001, "team", `backup { policy = "read" }
namespace "default" { object "vm.norca.io/VMStore" { capabilities = ["read", "write"] } }`))
	for _, dryRun := range []bool{true, false} {
		res := restore(inNamespace, dryRun)
		must.Eq(t, structs.ErrPermissionDenied.Error(), res.Error)
		must.Eq(t, "", res.Action)
		must.Eq(t, "", res.Description)
	}
	must.Nil(t, c.vmStore("company"))

	// Another source became the default one after the backup.
	_, err = c.applyObject(vmStoreObject("public", func(spec map[string]any) { spec["default"] = true }))
	must.NoError(t, err)
	must.StrContains(t, restore(c, false).Error, `the VMStore "public" is the default source already`)
	must.Nil(t, c.vmStore("company"))

	_, err = c.deleteReply(structs.VMGroup, structs.VMStoreKind, "public", "", false)
	must.NoError(t, err)
	must.Eq(t, "", restore(c, false).Error)
	must.NotNil(t, c.vmStore("company"))
}

// How long an answer takes must not tell whether a source is there: for a
// namespace that is not allowed, the images of the source are not read. The
// allocations show it without a clock. Not parallel, as AllocsPerRun asks.
func TestVMStoreImage_SameWorkIfNotAllowed(t *testing.T) {
	store := state.TestStateStore(t)
	find := func(name string) float64 {
		snap, err := store.Snapshot()
		must.NoError(t, err)
		return testing.AllocsPerRun(20, func() {
			if _, _, _, err := vmStoreImage(snap, "other", name); err == nil {
				t.Error("the namespace can use a source")
			}
		})
	}
	named, asDefault := find("company/debian-13"), find("debian-13")

	company := vmStoreObject("company", func(spec map[string]any) {
		spec["namespaces"], spec["default"] = []any{"prod"}, true
		images := spec["image"].(map[string]any)
		for i := range 1000 {
			images[fmt.Sprintf("image-%d", i)] = images["debian-13"]
		}
	})
	company.ID, company.Generation = uuid.Generate(), 1
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 10, vmStoreKinds()[0]))
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, 11, company, 0))

	// To read 1000 images takes thousands of them.
	const few = 100
	must.InDelta(t, named, find("company/debian-13"), few)
	must.InDelta(t, asDefault, find("debian-13"), few)
}

// Every start of a VM asks for its image, so the other images of the source must cost
// nothing. The allocations show it without a clock. Not parallel, as AllocsPerRun asks.
func TestVMStoreImage_SameWorkForManyImages(t *testing.T) {
	store := state.TestStateStore(t)
	must.NoError(t, store.UpsertObjectKind(structs.MsgTypeTestSetup, 10, vmStoreKinds()[0]))
	for i, name := range []string{"small", "large"} {
		obj := vmStoreObject(name, func(spec map[string]any) {
			images := spec["image"].(map[string]any)
			for j := range i * 1000 {
				images[fmt.Sprintf("image-%d", j)] = images["debian-13"]
			}
		})
		obj.ID, obj.Generation = uuid.Generate(), 1
		must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, uint64(11+i), obj, 0))
	}
	snap, err := store.Snapshot()
	must.NoError(t, err)
	find := func(name string) float64 {
		return testing.AllocsPerRun(20, func() {
			if _, _, _, err := vmStoreImage(snap, "default", name); err != nil {
				t.Error(err)
			}
		})
	}
	must.InDelta(t, find("small/debian-13"), find("large/debian-13"), 20)
}

// The image of a name: from the source that the name gives, or from the
// default source, and only for a namespace that the source allows.
func TestVMStoreImage(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()

	find := func(namespace, name string) (string, string, *structs.VMStoreImage, error) {
		t.Helper()
		snap, err := c.s.State().Snapshot()
		must.NoError(t, err)
		return vmStoreImage(snap, namespace, name)
	}
	// refusal checks that nothing but the error comes back, and returns it.
	refusal := func(code int, namespace, name string) string {
		t.Helper()
		store, image, found, err := find(namespace, name)
		must.Error(t, err)
		must.Eq(t, code, errCode(t, err))
		must.Eq(t, "", store+image)
		must.Nil(t, found)
		return err.Error()
	}

	noDefault := refusal(404, "prod", "debian-13")
	must.StrContains(t, noDefault, "default")
	notThere := refusal(structs.VMImageNoSourceCode, "other", "company/debian-13")

	_, err := c.applyObject(vmStoreObject("company", func(spec map[string]any) {
		spec["namespaces"], spec["default"] = []any{"prod", "ci"}, true
	}))
	must.NoError(t, err)
	_, err = c.applyObject(vmStoreObject("public", nil))
	must.NoError(t, err)

	for _, tt := range []struct{ namespace, name, store string }{
		{"prod", "company/debian-13", "company"},
		{"ci", "debian-13", "company"},
		{"prod", "public/debian-13", "public"},
		{"other", "public/debian-13", "public"},
	} {
		store, image, found, err := find(tt.namespace, tt.name)
		must.NoError(t, err, must.Sprint(tt))
		must.Eq(t, tt.store, store)
		must.Eq(t, "debian-13", image)
		must.Eq(t, &structs.VMStoreImage{URL: "https://images.example.com/debian-13.qcow2", Checksum: testVMImageDigest, Format: "qcow2"}, found)
	}

	// A namespace that the source does not allow gets the answer of a source
	// that is not there, by its name and as the default source, for an image
	// that the source has and for one that it has not.
	must.Eq(t, notThere, refusal(structs.VMImageNoSourceCode, "other", "company/debian-13"))
	must.Eq(t, strings.ReplaceAll(notThere, "debian-13", "none"), refusal(structs.VMImageNoSourceCode, "other", "company/none"))
	must.Eq(t, strings.ReplaceAll(notThere, "company", "missing"), refusal(structs.VMImageNoSourceCode, "other", "missing/debian-13"))
	must.Eq(t, strings.ReplaceAll(noDefault, "prod", "other"), refusal(404, "other", "debian-13"))
	must.Eq(t, strings.ReplaceAll(noDefault, "prod", "other"), refusal(404, "other", "none"))

	must.StrContains(t, refusal(404, "prod", "company/none"), `the source "company" has no image "none"`)
	must.StrContains(t, refusal(404, "prod", "none"), `the source "company" has no image "none"`)
	refusal(400, "prod", "https://images.example.com/debian-13.qcow2")

	// Two default sources can only be there if something went around the
	// object API: then no source is guessed.
	second := vmStoreObject("another", func(spec map[string]any) { spec["default"] = true })
	second.ID, second.Generation = uuid.Generate(), 1
	must.NoError(t, c.s.State().UpsertCustomObject(structs.MsgTypeTestSetup, 5000, second, 0))
	must.StrContains(t, refusal(409, "prod", "debian-13"), "more than one default source")
	store, _, found, err := find("other", "debian-13")
	must.NoError(t, err)
	must.Eq(t, "another", store)
	// It was stored without the defaults of the kind: the format is there
	// all the same.
	must.Eq(t, "qcow2", found.Format)
}
