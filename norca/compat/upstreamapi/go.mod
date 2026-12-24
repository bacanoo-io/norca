module github.com/hashicorp/nomad/api

go 1.27

require github.com/bacanoo-io/norca/norca/api v0.0.0-20230103221135-ce00d683f9be

require (
	github.com/davecgh/go-spew v1.1.1 // indirect
	github.com/gorilla/websocket v1.5.0 // indirect
	github.com/hashicorp/cronexpr v1.1.2 // indirect
	github.com/hashicorp/errwrap v1.0.0 // indirect
	github.com/hashicorp/go-cleanhttp v0.5.2 // indirect
	github.com/hashicorp/go-multierror v1.1.1 // indirect
	github.com/hashicorp/go-rootcerts v1.0.2 // indirect
	github.com/mitchellh/go-homedir v1.1.0 // indirect
	github.com/mitchellh/mapstructure v1.5.0 // indirect
	github.com/pmezard/go-difflib v1.0.0 // indirect
	golang.org/x/exp v0.0.0-20230728194245-b0cb94b80691 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

// Only for a build of this module alone: a replace applies only in the main module.
replace github.com/bacanoo-io/norca/norca/api => ../../api
