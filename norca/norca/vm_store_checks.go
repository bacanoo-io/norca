// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"maps"
	"net/http"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A source of images decides what runs in the VMs of every namespace that it
// allows, so only somebody with the right on the kind for the whole cluster
// writes it (object "write" on vm.norca.io/VMStore in the namespace "*"). The
// object API asks for that right, and the restore of single objects and the
// releases of Rigger go through the object API. What is checked here is the
// spec, and that there is one default source.

// makesDefaultVMStore reports whether the write can make a source the default
// one.
func makesDefaultVMStore(args *structs.CustomObjectApplyRequest, spec map[string]any) bool {
	return isVMStoreKind(args.Object.Group, args.Object.Kind) && spec["default"] == true && !args.DryRun
}

// lockDefaultVMStore takes Server.vmStoreLock for a write that can make a
// source the default one. Only somebody who may write a source gets to wait
// for it: others would learn from the wait that one is being written, and
// would hold up the writes of the administrators. The token is read again
// after the wait, as it can be gone by then; writeObject reads its rights and
// the state under the lock.
func (c *CustomObject) lockDefaultVMStore(args *structs.CustomObjectApplyRequest) (unlock func(), err error) {
	aclObj, err := c.srv.ResolveACL(args)
	if err != nil {
		return nil, err
	}
	ref := structs.ObjectKindRef(structs.VMGroup, structs.VMStoreKind)
	if !aclObj.AllowObjectOperation(acl.ObjectClusterNamespace, ref, acl.ObjectCapabilityWrite) {
		return nil, structs.ErrPermissionDenied
	}
	c.srv.vmStoreLock.Lock()
	if err := c.srv.Authenticate(c.ctx, args); err != nil {
		c.srv.vmStoreLock.Unlock()
		return nil, structs.ErrPermissionDenied
	}
	return c.srv.vmStoreLock.Unlock, nil
}

// checkVMStoreApply checks a source of images that is written through the
// object API. obj has the defaults of its schema. For a write that can make
// the source the default one, the caller holds Server.vmStoreLock.
func checkVMStoreApply(snap *state.StateSnapshot, obj *structs.CustomObject) error {
	// The error of the decoder has the names of the images in it.
	images, _ := obj.Spec["image"].(map[string]any)
	if err := structs.ValidateVMImageNames(maps.Keys(images)); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid VMStore: %v", err)
	}
	spec := &structs.VMStoreSpec{}
	if err := structs.DecodeObjectPart(obj.Spec, spec); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid VMStore: %v", err)
	}
	if err := spec.Validate(); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid VMStore: %v", err)
	}
	if !spec.Default {
		return nil
	}
	iter, err := snap.CustomObjects(nil, structs.VMGroup, structs.VMStoreKind, "", state.SortDefault)
	if err != nil {
		return err
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		if other := raw.(*structs.CustomObject); other.Name != obj.Name && other.Spec["default"] == true {
			return structs.NewErrRPCCodedf(http.StatusConflict,
				"the VMStore %q is the default source already: take default = true away from it first, in a change of its own", other.Name)
		}
	}
	return nil
}

// checkVMStoreStatusWrite refuses status writes through the object API: a
// source of images has no status.
func checkVMStoreStatusWrite() error {
	return structs.NewErrRPCCodedf(http.StatusForbidden, "a VMStore has no status")
}

// vmStoreImage returns the image that a job of the namespace names, with the
// name of its source: "<source>/<image>", or "<image>" for the default source.
//
// To a namespace that a source does not allow, the source is not there: the
// error is the same (403 for a named source, 404 for the default one), and it
// says nothing about the images of the source.
func vmStoreImage(snap *state.StateSnapshot, namespace, name string) (store string, img string, found *structs.VMStoreImage, err error) {
	store, img, err = structs.ParseVMImageName(name)
	if err != nil {
		return "", "", nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}
	var spec *structs.VMStoreSpec
	if store != "" {
		spec, err = namedVMStore(snap, namespace, store)
	} else {
		store, spec, err = defaultVMStore(snap, namespace)
	}
	if err != nil {
		return "", "", nil, err
	}
	stored := spec.Image[img]
	if stored == nil {
		return "", "", nil, structs.NewErrRPCCodedf(http.StatusNotFound, "the source %q has no image %q", store, img)
	}
	image := *stored
	if image.Format == "" {
		image.Format = structs.VMImageFormatQCOW2
	}
	return store, img, &image, nil
}

// namedVMStore returns the source with the name if the namespace can use it.
func namedVMStore(snap *state.StateSnapshot, namespace, name string) (*structs.VMStoreSpec, error) {
	obj, err := snap.CustomObjectByName(nil, structs.VMGroup, structs.VMStoreKind, "", name)
	if err != nil {
		return nil, err
	}
	if spec := vmStoreFor(obj, namespace); spec != nil {
		return spec, nil
	}
	return nil, structs.NewErrRPCCodedf(http.StatusForbidden,
		"the namespace %q can use no source of images with the name %q: an administrator makes a source as a VMStore and allows the namespace in it",
		namespace, name)
}

// defaultVMStore returns the default source, with its name, if the namespace
// can use it.
func defaultVMStore(snap *state.StateSnapshot, namespace string) (string, *structs.VMStoreSpec, error) {
	iter, err := snap.CustomObjects(nil, structs.VMGroup, structs.VMStoreKind, "", state.SortDefault)
	if err != nil {
		return "", nil, err
	}
	var name string
	var found *structs.VMStoreSpec
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj := raw.(*structs.CustomObject)
		if obj.Spec["default"] != true {
			continue
		}
		spec := vmStoreFor(obj, namespace)
		if spec == nil {
			continue
		}
		// checkVMStoreApply lets nobody write a second one. If there is one
		// all the same, a guess could start another image than the one that
		// was meant.
		if found != nil {
			return "", nil, structs.NewErrRPCCodedf(http.StatusConflict,
				`the namespace %q has more than one default source of images: name the source, as in "<source>/<image>"`, namespace)
		}
		name, found = obj.Name, spec
	}
	if found == nil {
		return "", nil, structs.NewErrRPCCodedf(http.StatusNotFound,
			`the namespace %q has no default source of images: name the source, as in "<source>/<image>", `+
				"or ask an administrator for a VMStore with default = true", namespace)
	}
	return name, found, nil
}

// vmStoreFor returns the spec of a source if the namespace can use it, or
// nil. A spec that cannot be read allows nobody.
//
// The rest of the spec is read only for a namespace that is allowed: the time
// that a thousand images take would tell the others that the source is there.
func vmStoreFor(obj *structs.CustomObject, namespace string) *structs.VMStoreSpec {
	access := &structs.VMStoreSpec{Namespaces: vmStoreNamespaces(obj)}
	if !access.AllowsNamespace(namespace) || obj == nil {
		return nil
	}
	spec := &structs.VMStoreSpec{}
	if err := structs.DecodeObjectPart(obj.Spec, spec); err != nil {
		return nil
	}
	return spec
}

// vmStoreNamespaces returns the namespaces of a source as VMStoreSpec has
// them: nil for every namespace. A source that is not there has an empty list,
// which allows nobody.
func vmStoreNamespaces(obj *structs.CustomObject) []string {
	var named any
	if obj != nil {
		var limited bool
		if named, limited = obj.Spec["namespaces"]; !limited {
			return nil
		}
	}
	values, _ := named.([]any)
	namespaces := make([]string, 0, len(values))
	for _, value := range values {
		if ns, ok := value.(string); ok {
			namespaces = append(namespaces, ns)
		}
	}
	return namespaces
}
