// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/rigger/resource"
)

// FileKind is what a file of a module holds, by its name (design 4.5).
type FileKind int

// The kinds of files of a module.
const (
	FileUnknown FileKind = iota
	FileMetadata
	FileVariables
	FileLocals
	FileModules
	FileOutputs
	FileResource
	// FileData is a file under files/, read by file() and templatefile().
	FileData
	// FileExample is a value file under examples/.
	FileExample
	// FileTest is a test file under tests/.
	FileTest
	// FileRegion is the value file of a region, regions/<region>.vars.hcl.
	FileRegion
	// FileDoc is the documentation, the license and the icon, and every
	// file of examples/ and tests/ that is no value file and no test: kept
	// and in the digest, not read.
	FileDoc
)

// ResourceType is a kind of resource as a file of a module holds it.
type ResourceType struct {
	// Kind is the kind of the resource.
	Kind resource.Kind
	// Block is the type of the one block of the file.
	Block string
	// Unlabelled is a block without a label: a kind that exists once in a
	// region (the scheduler and the autopilot configuration), named in
	// the module by its file alone.
	Unlabelled bool
	// KeyLabel is a block whose label is the key of the object, not the
	// name of the file: a key of the Consul KV, which holds slashes and
	// dots no file name has. The resource is named by its file.
	KeyLabel bool
}

// KindAudit is the kind of an audit declaration (design 12.8). It is not
// one of the kinds of the release API yet.
const KindAudit resource.Kind = "audit"

// resourceTypes maps the extension of a resource file to its type. The block
// of a kind is the one Norca reads for it where the design names it (a job,
// an ACL policy, a Variable), the name of the object in snake case for an
// ACL role, auth method and binding rule; for the others it is the
// extension, until the kind is implemented (design 4.5).
var resourceTypes = map[string]ResourceType{
	"norca":       {Kind: resource.KindJob, Block: "job"},
	attrNamespace: {Kind: resource.KindNamespace, Block: attrNamespace},
	"quota":       {Kind: resource.KindQuota, Block: "quota"},
	"pool":        {Kind: resource.KindNodePool, Block: "node_pool"},
	"acl":         {Kind: resource.KindACLPolicy, Block: "policy"},
	"role":        {Kind: resource.KindACLRole, Block: "role"},
	"auth":        {Kind: resource.KindACLAuthMethod, Block: "auth_method"},
	"binding":     {Kind: resource.KindACLBindingRule, Block: "binding_rule"},
	"network":     {Kind: resource.KindNetworkPolicy, Block: "network_policy"},
	"intention":   {Kind: resource.KindServiceIntention, Block: "intention"},
	"var":         {Kind: resource.KindVariable, Block: "variable"},
	"volume":      {Kind: resource.KindVolume, Block: "volume"},
	"kv":          {Kind: resource.KindKVEntry, Block: "kv_entry", KeyLabel: true},
	"kind":        {Kind: resource.KindObjectKind, Block: "kind"},
	"admission":   {Kind: resource.KindAdmissionPolicy, Block: "admission"},
	"external":    {Kind: resource.KindExternalService, Block: "external"},
	"object":      {Kind: resource.KindObject, Block: "object"},
	"audit":       {Kind: KindAudit, Block: "audit"},

	"admin-network": {Kind: resource.KindAdminNetworkPolicy, Block: "admin_network_policy"},
	"scheduler":     {Kind: resource.KindSchedulerConfig, Block: "scheduler_config", Unlabelled: true},
	"autopilot":     {Kind: resource.KindAutopilotConfig, Block: "autopilot_config", Unlabelled: true},
}

// ResourceBlocks returns the block types of the resource files, sorted.
func ResourceBlocks() []string {
	out := make([]string, 0, len(resourceTypes))
	for _, rt := range resourceTypes {
		out = append(out, rt.Block)
	}

	slices.Sort(out)

	return out
}

// resourceName is the name of a resource: the part of its file name before
// the extension, and the label of its block.
var resourceName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// docFiles are the files of the documentation, the license and the icon.
var docFiles = map[string]bool{
	"README.md":    true,
	"CHANGELOG.md": true,
	"LICENSE":      true,
	"NOTICE":       true,
	"icon.png":     true,
}

// Classify says what the file at p (slash separated, relative to the module)
// holds. For a resource file it gives the type and the name of the
// resource, for the file of a region the region. Hidden files (a name that
// starts with a dot) are FileDoc.
func Classify(p string) (FileKind, ResourceType, string) {
	dir, name := path.Split(p)
	if strings.HasPrefix(name, ".") {
		return FileDoc, ResourceType{}, ""
	}

	switch top, _, _ := strings.Cut(dir, "/"); top {
	case "":
		return classifyTop(name)
	case "files":
		return FileData, ResourceType{}, ""
	case "examples":
		if dir == "examples/" && strings.HasSuffix(name, ".vars.hcl") {
			return FileExample, ResourceType{}, ""
		}

		// A readme, a fixture: any file is the module's own (design 4.5).
		return FileDoc, ResourceType{}, ""
	case "tests":
		if dir == "tests/" && strings.HasSuffix(name, ".riggertest.hcl") {
			return FileTest, ResourceType{}, ""
		}

		return FileDoc, ResourceType{}, ""
	case RegionsDir:
		if region, diag := regionOf(p, p); diag == nil {
			return FileRegion, ResourceType{}, region
		}
	}

	return FileUnknown, ResourceType{}, ""
}

func classifyTop(name string) (FileKind, ResourceType, string) {
	switch name {
	case "metadata.hcl":
		return FileMetadata, ResourceType{}, ""
	case "variables.hcl":
		return FileVariables, ResourceType{}, ""
	case "locals.hcl":
		return FileLocals, ResourceType{}, ""
	case "modules.hcl":
		return FileModules, ResourceType{}, ""
	case "outputs.hcl":
		return FileOutputs, ResourceType{}, ""
	}

	if docFiles[name] {
		return FileDoc, ResourceType{}, ""
	}

	rt, stem, known := resourceFile(name)
	if !known || !resourceName.MatchString(stem) {
		return FileUnknown, ResourceType{}, ""
	}

	return FileResource, rt, stem
}

// resourceFile splits the name of a file into the type of resource its
// extension names and the part before the extension, the name of the
// resource; known is false for a name whose extension names no kind. The
// name before it is not checked (resourceName).
func resourceFile(name string) (rt ResourceType, stem string, known bool) {
	base, ok := strings.CutSuffix(name, ".hcl")
	if !ok {
		return ResourceType{}, "", false
	}

	stem, ext, found := strings.CutLast(base, ".")
	if !found {
		return ResourceType{}, "", false
	}

	rt, known = resourceTypes[ext]

	return rt, stem, known
}
