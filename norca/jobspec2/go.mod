module github.com/bacanoo-io/norca/norca/jobspec2

go 1.27

toolchain go1.27.3

// The api module is in this repository.
replace github.com/bacanoo-io/norca/norca/api => ../api

require (
	github.com/bacanoo-io/norca/norca/api v0.0.0-20230103221135-ce00d683f9be
	github.com/hashicorp/go-cty-funcs v0.0.0-20200930094925-2721b1e36840
	github.com/hashicorp/hcl/v2 v2.25.0
	github.com/mitchellh/reflectwalk v1.0.2
	github.com/shoenig/test v1.11.0
	github.com/stretchr/testify v1.12.1
	github.com/zclconf/go-cty v1.20.0
	github.com/zclconf/go-cty-yaml v1.0.3
)

require (
	github.com/agext/levenshtein v1.2.1 // indirect
	github.com/apparentlymart/go-cidr v1.0.1 // indirect
	github.com/apparentlymart/go-textseg/v15 v15.0.0 // indirect
	github.com/apparentlymart/go-textseg/v17 v17.0.1 // indirect
	github.com/bmatcuk/doublestar v1.1.5 // indirect
	github.com/google/go-cmp v0.6.0 // indirect
	github.com/google/uuid v1.1.1 // indirect
	github.com/gorilla/websocket v1.5.0 // indirect
	github.com/hashicorp/cronexpr v1.1.2 // indirect
	github.com/hashicorp/errwrap v1.0.0 // indirect
	github.com/hashicorp/go-cleanhttp v0.5.2 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/hashicorp/go-rootcerts v1.0.2 // indirect
	github.com/mitchellh/go-homedir v1.1.0 // indirect
	github.com/mitchellh/go-wordwrap v1.0.1 // indirect
	github.com/mitchellh/mapstructure v1.5.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.0.0-20220517005047-85d78b3ac167 // indirect
	golang.org/x/exp v0.0.0-20230728194245-b0cb94b80691 // indirect
	golang.org/x/mod v0.29.0 // indirect
	golang.org/x/sync v0.18.0 // indirect
	golang.org/x/text v0.31.0 // indirect
	golang.org/x/tools v0.38.0 // indirect
)

// hcl and go-cty come from the forks of the organization. The hcl fork is
// v2.25.0 with the patches the job decoder needs: EvalContext.UndefinedVariable
// (runtime references such as ${node.class} are kept as text), the custom
// decoders of gohcl, labeled blocks decoded into maps, and dynamic blocks
// that interpolate into maps. Every module that builds the decoder names both
// forks, as a replace applies only in the main module.
replace github.com/hashicorp/hcl/v2 => github.com/bacanoo-io/hcl/v2 v2.25.1-norca.1

replace github.com/zclconf/go-cty => github.com/bacanoo-io/go-cty v1.20.0
