module github.com/bacanoo-io/norca/norca/helper/resourcespec

go 1.27

toolchain go1.27.5

// The api and externalspec modules are in this repository.
replace (
	github.com/bacanoo-io/norca/norca/api => ../../api
	github.com/bacanoo-io/norca/norca/helper/externalspec => ../externalspec
)

require (
	github.com/bacanoo-io/norca/norca/api v0.0.0-20230103221135-ce00d683f9be
	github.com/bacanoo-io/norca/norca/helper/externalspec v0.0.0
	github.com/hashicorp/go-cty-funcs v0.0.0-20200930094925-2721b1e36840
	github.com/hashicorp/go-multierror v1.1.1
	github.com/hashicorp/hcl v1.0.1-0.20201016140508-a07e7d50bbee
	github.com/hashicorp/hcl/v2 v2.25.0
	github.com/mitchellh/mapstructure v1.5.0
	github.com/shoenig/test v1.11.0
	github.com/zclconf/go-cty v1.20.0
	golang.org/x/text v0.43.0
)

require (
	github.com/agext/levenshtein v1.2.1 // indirect
	github.com/apparentlymart/go-textseg/v15 v15.0.0 // indirect
	github.com/apparentlymart/go-textseg/v17 v17.0.1 // indirect
	github.com/bmatcuk/doublestar v1.1.5 // indirect
	github.com/google/go-cmp v0.6.0 // indirect
	github.com/gorilla/websocket v1.5.0 // indirect
	github.com/hashicorp/cronexpr v1.1.2 // indirect
	github.com/hashicorp/errwrap v1.0.0 // indirect
	github.com/hashicorp/go-cleanhttp v0.5.2 // indirect
	github.com/hashicorp/go-rootcerts v1.0.2 // indirect
	github.com/mitchellh/go-homedir v1.1.0 // indirect
	github.com/mitchellh/go-wordwrap v1.0.1 // indirect
	golang.org/x/exp v0.0.0-20230728194245-b0cb94b80691 // indirect
	golang.org/x/mod v0.41.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/tools v0.51.0 // indirect
)

// hcl and go-cty come from the forks of the organization. The hcl fork is
// v2.25.0 with the patches the job decoder needs: EvalContext.UndefinedVariable
// (runtime references such as ${node.class} are kept as text), the custom
// decoders of gohcl, labeled blocks decoded into maps, and dynamic blocks
// that interpolate into maps. Every module that builds the decoder names both
// forks, as a replace applies only in the main module.
replace github.com/hashicorp/hcl/v2 => github.com/bacanoo-io/hcl/v2 v2.25.1-norca.1

replace github.com/zclconf/go-cty => github.com/bacanoo-io/go-cty v1.20.0
