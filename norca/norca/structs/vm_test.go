// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func testVMStoreSpec() *VMStoreSpec {
	return &VMStoreSpec{
		Use:        "images",
		Type:       "https",
		Namespaces: []string{"prod", "ci"},
		Image: map[string]*VMStoreImage{
			"debian-13": {
				URL:      "https://images.example.com/debian-13.qcow2",
				Checksum: "sha256:" + strings.Repeat("0a", 32),
			},
		},
	}
}

// testDigests returns different digests, always the same ones.
func testDigests(n int) []string {
	digests := make([]string, n)
	for i := range digests {
		digests[i] = fmt.Sprintf("sha256:%064x", i)
	}
	return digests
}

func TestVMStoreSpec_Validate(t *testing.T) {
	ci.Parallel(t)

	image := func(change func(img *VMStoreImage)) func(*VMStoreSpec) {
		return func(s *VMStoreSpec) { change(s.Image["debian-13"]) }
	}
	// The errors of an image name the image, and no error repeats the
	// address: it can have a password in it.
	tests := []struct {
		name   string
		change func(*VMStoreSpec)
		errs   []string
	}{
		{name: "as it is", change: func(*VMStoreSpec) {}},
		{name: "every namespace", change: func(s *VMStoreSpec) { s.Namespaces = nil }},
		{name: "format raw", change: image(func(i *VMStoreImage) { i.Format = "raw" })},
		{name: "format qcow2", change: image(func(i *VMStoreImage) { i.Format = "qcow2" })},
		{name: "address with a port and a query", change: image(func(i *VMStoreImage) { i.URL = "https://images.example.com:8443/d.qcow2?v=1" })},

		{name: "no use", change: func(s *VMStoreSpec) { s.Use = "" }, errs: []string{"use"}},
		{name: "use backups", change: func(s *VMStoreSpec) { s.Use = "backups" }, errs: []string{"use is not supported", `"images"`}},
		{name: "no type", change: func(s *VMStoreSpec) { s.Type = "" }, errs: []string{"type"}},
		{name: "type s3", change: func(s *VMStoreSpec) { s.Type = "s3" }, errs: []string{"type is not supported", `"https"`}},
		{name: "no image", change: func(s *VMStoreSpec) { s.Image = nil }, errs: []string{"neither image nor blocked"}},
		{name: "no image and an empty list", change: func(s *VMStoreSpec) { s.Image, s.Blocked = nil, []string{} }, errs: []string{"neither image nor blocked"}},
		{name: "blocked", change: func(s *VMStoreSpec) { s.Blocked = testDigests(1000) }},
		{name: "blocked alone", change: func(s *VMStoreSpec) { s.Image, s.Blocked = nil, testDigests(1) }},
		{name: "blocked is empty", change: func(s *VMStoreSpec) { s.Blocked = []string{} }},
		{name: "blocked is one of its images", change: func(s *VMStoreSpec) { s.Blocked = []string{s.Image["debian-13"].Checksum} }},
		{name: "blocked too many", change: func(s *VMStoreSpec) { s.Blocked = testDigests(1001) }, errs: []string{"at most 1000", "1001"}},
		{name: "blocked twice", change: func(s *VMStoreSpec) { s.Blocked = append(testDigests(3), testDigests(2)[1]) }, errs: []string{"entry 4 is the same as entry 2"}},
		{name: "blocked without its kind", change: func(s *VMStoreSpec) { s.Blocked = append(testDigests(2), strings.Repeat("0a", 32)) }, errs: []string{"entry 3", "sha256:"}},
		{name: "blocked in capitals", change: func(s *VMStoreSpec) { s.Blocked = []string{strings.ToUpper(testDigests(1)[0])} }, errs: []string{"entry 1", "lower case"}},
		{name: "blocked is an address", change: func(s *VMStoreSpec) { s.Blocked = []string{"https://bob:s3cret@example.com"} }, errs: []string{"entry 1"}},
		{name: "image without content", change: func(s *VMStoreSpec) { s.Image["empty"] = nil }, errs: []string{`image "empty"`}},
		{name: "image name with a space", change: func(s *VMStoreSpec) { s.Image["s3cret 13"] = s.Image["debian-13"] }, errs: []string{"name of an image"}},
		{name: "image name is an address", change: func(s *VMStoreSpec) { s.Image["https://h/?t=s3cret"] = nil }, errs: []string{"name of an image"}},
		{name: "image without a name", change: func(s *VMStoreSpec) { s.Image[""] = s.Image["debian-13"] }, errs: []string{"name of an image"}},
		{name: "empty list of namespaces", change: func(s *VMStoreSpec) { s.Namespaces = []string{} }, errs: []string{"namespaces is empty", "leave it out"}},
		{name: "namespace with a glob", change: func(s *VMStoreSpec) { s.Namespaces = []string{"prod", "*"} }, errs: []string{"name in namespaces"}},
		{name: "empty namespace", change: func(s *VMStoreSpec) { s.Namespaces = []string{""} }, errs: []string{"name in namespaces"}},

		{name: "no address", change: image(func(i *VMStoreImage) { i.URL = "" }), errs: []string{`image "debian-13"`, "url"}},
		{name: "http", change: image(func(i *VMStoreImage) { i.URL = "http://s3cret.example.com/d.qcow2" }), errs: []string{`image "debian-13"`, "https"}},
		{name: "file", change: image(func(i *VMStoreImage) { i.URL = "file:///s3cret" }), errs: []string{`image "debian-13"`, "https"}},
		{name: "path", change: image(func(i *VMStoreImage) { i.URL = "/s3cret/d.qcow2" }), errs: []string{`image "debian-13"`, "https"}},
		{name: "no host", change: image(func(i *VMStoreImage) { i.URL = "https:///s3cret" }), errs: []string{`image "debian-13"`, "host"}},
		{name: "port without a host", change: image(func(i *VMStoreImage) { i.URL = "https://:443/s3cret" }), errs: []string{`image "debian-13"`, "host"}},
		{name: "user", change: image(func(i *VMStoreImage) { i.URL = "https://s3cret@example.com/d.qcow2" }), errs: []string{`image "debian-13"`, "user name"}},
		{name: "user and password", change: image(func(i *VMStoreImage) { i.URL = "https://bob:s3cret@example.com/d.qcow2" }), errs: []string{`image "debian-13"`, "user name"}},
		{name: "address with a fragment", change: image(func(i *VMStoreImage) { i.URL += "#s3cret" }), errs: []string{`image "debian-13"`, `"#"`}},
		{name: "address with an empty fragment", change: image(func(i *VMStoreImage) { i.URL += "#" }), errs: []string{`image "debian-13"`, `"#"`}},
		{name: "address that does not parse", change: image(func(i *VMStoreImage) { i.URL = "https://bob:s3cret@example.com:x/d.qcow2" }), errs: []string{`image "debian-13"`, "url"}},

		{name: "no checksum", change: image(func(i *VMStoreImage) { i.Checksum = "" }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum without its kind", change: image(func(i *VMStoreImage) { i.Checksum = strings.Repeat("0a", 32) }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum of 63 digits", change: image(func(i *VMStoreImage) { i.Checksum = i.Checksum[:len(i.Checksum)-1] }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum of 65 digits", change: image(func(i *VMStoreImage) { i.Checksum += "0" }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum in capitals", change: image(func(i *VMStoreImage) { i.Checksum = "sha256:" + strings.Repeat("0A", 32) }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum of another kind", change: image(func(i *VMStoreImage) { i.Checksum = "sha512:" + strings.Repeat("0a", 64) }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "format vmdk", change: image(func(i *VMStoreImage) { i.Format = "vmdk" }), errs: []string{`image "debian-13"`, "format is not supported", `"qcow2" or "raw"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := testVMStoreSpec()
			tt.change(spec)
			err := spec.Validate()
			if tt.errs == nil {
				must.NoError(t, err)
				return
			}
			must.Error(t, err)
			for _, want := range tt.errs {
				must.StrContains(t, err.Error(), want)
			}
			must.StrNotContains(t, err.Error(), "s3cret")
		})
	}
}

// The error of the decoder names what it found; ours names only the keys that a
// source has.
func TestDecodeVMStoreSpec(t *testing.T) {
	ci.Parallel(t)

	encoded, err := EncodeObjectPart(testVMStoreSpec())
	must.NoError(t, err)
	spec, err := DecodeVMStoreSpec(encoded)
	must.NoError(t, err)
	must.Eq(t, testVMStoreSpec(), spec)

	blocked := &VMStoreSpec{Use: "images", Type: "https", Blocked: testDigests(2)}
	encoded, err = EncodeObjectPart(blocked)
	must.NoError(t, err)
	must.Eq(t, map[string]any{"use": "images", "type": "https", "blocked": []any{testDigests(2)[0], testDigests(2)[1]}}, encoded)
	spec, err = DecodeVMStoreSpec(encoded)
	must.NoError(t, err)
	must.Eq(t, blocked, spec)

	const wrongType, unknown = `the value of %q has the wrong type`, "a key is unknown"
	for _, tt := range []struct {
		name string
		part map[string]any
		want string
	}{
		{"use", map[string]any{"use": 1}, fmt.Sprintf(wrongType, "use")},
		{"key in capitals", map[string]any{"USE": 1}, fmt.Sprintf(wrongType, "use")},
		{"default", map[string]any{"default": "s3cret"}, fmt.Sprintf(wrongType, "default")},
		{"namespaces", map[string]any{"namespaces": map[string]any{"s3cret": "s3cret"}}, fmt.Sprintf(wrongType, "namespaces")},
		{"blocked", map[string]any{"blocked": "s3cret"}, fmt.Sprintf(wrongType, "blocked")},
		{"image", map[string]any{"image": map[string]any{"s3cret": "s3cret"}}, fmt.Sprintf(wrongType, "image")},
		{"key of an image", map[string]any{"Image": map[string]any{"s3cret": map[string]any{"url": []any{"s3cret"}}}}, fmt.Sprintf(wrongType, "image")},
		{"unknown key", map[string]any{"s3cret": "s3cret"}, unknown},
		{"unknown key of an image", map[string]any{"image": map[string]any{"s3cret": map[string]any{"s3cret": 1}}}, unknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeVMStoreSpec(tt.part)
			must.ErrorContains(t, err, tt.want)
			must.StrNotContains(t, err.Error(), "s3cret")
		})
	}
}

func TestVMStoreSpec_AllowsNamespace(t *testing.T) {
	ci.Parallel(t)

	spec := testVMStoreSpec()
	must.True(t, spec.AllowsNamespace("prod"))
	must.True(t, spec.AllowsNamespace("ci"))
	for _, ns := range []string{"default", "pro", "prod2", "Prod", "", "*"} {
		must.False(t, spec.AllowsNamespace(ns), must.Sprintf("namespace %q", ns))
	}
	spec.Namespaces = nil
	must.True(t, spec.AllowsNamespace("default"))
	spec.Namespaces = []string{}
	must.False(t, spec.AllowsNamespace("default"))
}

// An empty list of namespaces must not get lost on the way into an object: a
// source without the key is open for all.
func TestVMStoreSpec_EncodeKeepsTheEmptyList(t *testing.T) {
	ci.Parallel(t)

	spec := testVMStoreSpec()
	spec.Namespaces = []string{}
	encoded, err := EncodeObjectPart(spec)
	must.NoError(t, err)
	must.Eq(t, any([]any{}), encoded["namespaces"])

	spec.Namespaces = nil
	encoded, err = EncodeObjectPart(spec)
	must.NoError(t, err)
	must.MapNotContainsKey(t, encoded, "namespaces")
}

func TestParseVMImageName(t *testing.T) {
	ci.Parallel(t)

	for _, tt := range []struct{ name, store, image string }{
		{"company/debian-13", "company", "debian-13"},
		{"debian-13", "", "debian-13"},
		{"company/Debian_13.2", "company", "Debian_13.2"},
	} {
		store, image, err := ParseVMImageName(tt.name)
		must.NoError(t, err, must.Sprint(tt.name))
		must.Eq(t, tt.store, store)
		must.Eq(t, tt.image, image)
	}

	for _, name := range []string{
		"", "/", "a/b/c", "/etc/passwd", "company/", "/debian-13", "company//debian-13", "..", "../debian-13", "company/..",
		"${meta.image}", "company/${meta.image}", "debian 13", " debian-13", "debian-13\n", `c:\images\debian`,
		"https://x/y", "https://bob:s3cret@example.com/y", "bob:s3cret@example.com/y", strings.Repeat("a", 129),
	} {
		store, image, err := ParseVMImageName(name)
		must.Error(t, err, must.Sprintf("name %q", name))
		must.StrNotContains(t, err.Error(), "s3cret")
		must.Eq(t, "", store+image)
	}
}

func TestParseVMTaskConfig(t *testing.T) {
	ci.Parallel(t)

	digest := "sha256:" + strings.Repeat("0a", 32)

	// The config of the design, and what is there if the job says nothing.
	config, err := ParseVMTaskConfig(map[string]any{
		"image": "public/debian-13", "root_size": "20GiB", "vcpus": 2, "firmware": "uefi", "agent": true,
	})
	must.NoError(t, err)
	must.Eq(t, &VMTaskConfig{Image: "public/debian-13", RootSize: 20 << 30, VCPUs: 2, Firmware: "uefi", Agent: true, Hypervisor: "qemu"}, config)

	config, err = ParseVMTaskConfig(map[string]any{"image": "debian-13", "root_size": "20GiB", "firmware": nil, "qemu": nil})
	must.NoError(t, err)
	must.Eq(t, &VMTaskConfig{Image: "debian-13", RootSize: 20 << 30, Firmware: "uefi", Hypervisor: "qemu"}, config)

	// Every key, with a block and numbers as each way to the servers makes them.
	machine := map[string]any{"machine": "pc-q35-7.2"}
	for name, form := range map[string]struct{ vcpus, qemu any }{
		"job file":        {4, []map[string]any{machine}},
		"JSON":            {float64(4), []any{machine}},
		"JSON, an object": {float64(4), machine},
		"wire":            {int64(4), []any{machine}},
		"wire, unsigned":  {uint64(4), []any{machine}},
	} {
		config, err := ParseVMTaskConfig(map[string]any{
			"image": "company/debian-13", "image_digest": digest, "root_size": "100GiB", "vcpus": form.vcpus, "firmware": "bios",
			"agent": false, "hypervisor": "qemu", "pool": "fast", "user_data": "local/user-data", "console_log": false, "qemu": form.qemu,
		})
		must.NoError(t, err, must.Sprint(name))
		must.Eq(t, &VMTaskConfig{Image: "company/debian-13", ImageDigest: digest, RootSize: 100 << 30, VCPUs: 4,
			Firmware: "bios", Hypervisor: "qemu", Pool: "fast", QEMUMachine: "pc-q35-7.2"}, config, must.Sprint(name))
	}
	config, err = ParseVMTaskConfig(map[string]any{"image": "d", "root_size": "1GiB", "user_data": "secrets/user-data"})
	must.NoError(t, err)
	must.NotNil(t, config)
	config, err = ParseVMTaskConfig(map[string]any{"image": "d", "root_size": "1GiB", "vcpus": 1024})
	must.NoError(t, err)
	must.Eq(t, 1024, config.VCPUs)
	for _, name := range []string{"pc-i440fx-7.2", "pc-q35-rhel9.4.0", "virt-8.2", "pc-q35-6.2-hpb"} {
		config, err := ParseVMTaskConfig(map[string]any{"image": "d", "root_size": "1GiB", "qemu": map[string]any{"machine": name}})
		must.NoError(t, err, must.Sprint(name))
		must.Eq(t, name, config.QEMUMachine)
	}
}

// Each error names the key and says what to write. None repeats a value: any of
// them can be an address or a file with a password in it.
func TestParseVMTaskConfig_Refuses(t *testing.T) {
	ci.Parallel(t)

	const secret = "https://user:s3cret@images.example.com/d.qcow2?t=s3cret"
	block := func(machine any) any { return []map[string]any{{"machine": machine}} }
	tests := []struct {
		name string
		key  string
		val  any
		errs []string
	}{
		{"no image", "image", nil, []string{"config.image is required"}},
		{"image is an address", "image", secret, []string{"config.image: invalid name of an image", "<source>/<image>"}},
		{"image is a variable", "image", "${meta.s3cret}", []string{"config.image: invalid name"}},
		{"image is a path", "image", "/etc/s3cret", []string{"config.image: invalid name"}},
		{"image is a list", "image", []any{secret}, []string{"config.image must be a string"}},
		{"digest", "image_digest", secret, []string{"config.image_digest must be", "sha256:", "leave it out"}},
		{"digest in capitals", "image_digest", "sha256:" + strings.Repeat("0A", 32), []string{"config.image_digest must be"}},
		{"no root_size", "root_size", nil, []string{"config.root_size is required", `"20GiB"`}},
		{"root_size", "root_size", secret, []string{"config.root_size must be a size", `"20GiB"`}},
		{"root_size without a unit", "root_size", "20", []string{"config.root_size must be a size"}},
		{"root_size in bytes", "root_size", "21474836480", []string{"config.root_size must be a size with its unit", `"20GiB"`}},
		{"root_size in bytes with commas", "root_size", "21,474,836,480 ", []string{"config.root_size must be a size with its unit"}},
		{"root_size is a number", "root_size", 20, []string{"config.root_size must be a string"}},
		{"root_size too large", "root_size", "8000PiB", []string{"config.root_size must be a size"}},
		{"vcpus is a text", "vcpus", "${meta.s3cret}", []string{"config.vcpus must be a whole number from 1 to 1024"}},
		{"vcpus is no whole number", "vcpus", 1.5, []string{"config.vcpus must be a whole number"}},
		{"vcpus is none", "vcpus", 0, []string{"config.vcpus must be a whole number"}},
		{"vcpus is negative", "vcpus", -1, []string{"config.vcpus must be a whole number"}},
		{"vcpus is too many", "vcpus", uint64(1) << 63, []string{"config.vcpus must be a whole number"}},
		{"vcpus is one too many", "vcpus", 1025, []string{"config.vcpus must be a whole number from 1 to 1024"}},
		{"firmware", "firmware", secret, []string{`config.firmware must be "uefi" or "bios"`}},
		{"agent", "agent", secret, []string{"config.agent must be true or false"}},
		{"console_log", "console_log", secret, []string{"config.console_log must be true or false"}},
		{"hypervisor", "hypervisor", "s3cret", []string{`config.hypervisor must be "qemu"`}},
		{"pool", "pool", 5, []string{"config.pool must be a string"}},
		{"pool is a path", "pool", "../s3cret", []string{"config.pool must be the name of a pool"}},
		{"pool is a path of the host", "pool", "/s3cret", []string{"config.pool must be the name of a pool"}},
		{"pool is a variable", "pool", "${meta.s3cret}", []string{"config.pool must be the name of a pool"}},
		{"pool is empty", "pool", "", []string{"config.pool must be the name of a pool"}},
		{"user_data has a variable", "user_data", "local/${NORCA_META_s3cret}", []string{"config.user_data must be the path", "without a variable"}},
		{"user_data has a directive", "user_data", "secrets/%{ if true }s3cret%{ endif }", []string{"config.user_data must be the path", "without a variable"}},
		{"user_data is the data itself", "user_data", "#cloud-config\npassword: s3cret", []string{"config.user_data must be the path", `"local/user-data"`}},
		{"user_data of the host", "user_data", "/etc/s3cret", []string{"config.user_data must be the path"}},
		{"user_data out of the task", "user_data", "local/../../s3cret", []string{"config.user_data must be the path"}},
		{"user_data with more lines", "user_data", "local/s3cret\nmore", []string{"config.user_data must be the path"}},
		{"user_data is a directory", "user_data", "local/", []string{"config.user_data must be the path"}},
		{"machine without a number", "qemu", block("q35"), []string{"config.qemu.machine must have a number", `"pc-q35-7.2"`}},
		{"machine of one distribution", "qemu", block("pc-q35-jammy"), []string{"config.qemu.machine must have a number"}},
		{"machine closes the constraint", "qemu", block("pc-q35-7.2} ${meta.s3cret"), []string{"config.qemu.machine must have a number"}},
		{"machine is long", "qemu", block("pc-7.2" + strings.Repeat("s3cret", 20)), []string{"config.qemu.machine must have a number"}},
		{"machine is a number", "qemu", block(7), []string{"config.qemu.machine must be a string"}},
		{"unknown key in qemu", "qemu", []any{map[string]any{"args": secret}}, []string{`config.qemu: the key "args" is unknown`, "machine"}},
		{"qemu two times", "qemu", []map[string]any{{}, {}}, []string{"config.qemu must be one block"}},
		{"qemu two times in JSON", "qemu", []any{map[string]any{}, map[string]any{}}, []string{"config.qemu must be one block"}},
		{"qemu is a text", "qemu", secret, []string{"config.qemu must be one block"}},
		{"unknown key", "imge", secret, []string{`config: the key "imge" is unknown`, "root_size", "user_data"}},
		{"a key in capitals", "Image", secret, []string{"config: a key is unknown", "root_size"}},
		{"an address as a key", secret, "x", []string{"config: a key is unknown", "root_size"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{"image": "debian-13", "root_size": "20GiB", "vcpus": 2}
			raw[tc.key] = tc.val
			_, err := ParseVMTaskConfig(raw)
			for _, text := range tc.errs {
				must.ErrorContains(t, err, text)
			}
			must.StrNotContains(t, err.Error(), "s3cret")
		})
	}

	// The client replaces variables in each text of the config before the driver
	// gets it. So none can have one, or what was checked here is not what the
	// driver reads.
	for _, variable := range []string{"${meta.x}", "%{ if true }x%{ endif }"} {
		for key, form := range map[string]func(string) any{
			"image":        func(s string) any { return "company/" + s },
			"image_digest": func(s string) any { return "sha256:" + s },
			"root_size":    func(s string) any { return s + "GiB" },
			"vcpus":        func(s string) any { return s },
			"firmware":     func(s string) any { return s },
			"agent":        func(s string) any { return s },
			"hypervisor":   func(s string) any { return s },
			"pool":         func(s string) any { return "fast" + s },
			"user_data":    func(s string) any { return "local/" + s },
			"console_log":  func(s string) any { return s },
			"qemu":         func(s string) any { return block("pc-q35-7.2" + s) },
		} {
			must.SliceContains(t, vmTaskKeys, key)
			raw := map[string]any{"image": "debian-13", "root_size": "20GiB", "vcpus": 2}
			raw[key] = form(variable)
			_, err := ParseVMTaskConfig(raw)
			must.ErrorContains(t, err, "config."+key, must.Sprint(variable))
		}
	}

	// All faults at once, always in the same order, with what could be read.
	config, err := ParseVMTaskConfig(map[string]any{"image": secret, "vcpus": 3, "firmware": "x", "b": 1, "a": 1})
	must.Eq(t, 3, config.VCPUs)
	merr, ok := err.(interface{ WrappedErrors() []error })
	must.True(t, ok)
	must.Len(t, 5, merr.WrappedErrors())
	text := err.Error()
	must.Less(t, strings.Index(text, `key "b"`), strings.Index(text, `key "a"`))
	_, again := ParseVMTaskConfig(map[string]any{"image": secret, "vcpus": 3, "firmware": "x", "b": 1, "a": 1})
	must.EqError(t, again, text)

	_, err = ParseVMTaskConfig(nil)
	must.ErrorContains(t, err, "config.image is required")
}
