// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
)

func TestTemplate_Validate_NegativeTimes(t *testing.T) {
	ci.Parallel(t)

	must.ErrorContains(t, (&ChangeScript{Command: "/bin/reload", Timeout: -time.Second}).Validate(),
		"timeout of the change script can't be negative")
	must.NoError(t, (&ChangeScript{Command: "/bin/reload"}).Validate())

	negative, second := pointer.Of(-time.Second), pointer.Of(time.Second)
	must.EqError(t, (&WaitConfig{Min: negative}).Validate(), "wait min can't be negative (got -1s)")
	must.EqError(t, (&WaitConfig{Max: negative}).Validate(), "wait max can't be negative (got -1s)")
	must.ErrorContains(t, (&WaitConfig{Min: negative, Max: second}).Validate(), "wait min")
	must.EqError(t, (&WaitConfig{Min: pointer.Of(time.Minute), Max: second}).Validate(),
		"wait min 1m0s is greater than max 1s")
	must.NoError(t, (&WaitConfig{Min: second}).Validate())
	must.NoError(t, (&WaitConfig{Min: pointer.Of(time.Duration(0)), Max: second}).Validate())
}

func TestTaskGroup_Validate_TaskPorts(t *testing.T) {
	ci.Parallel(t)

	validate := func(ofTasks ...Networks) error {
		tg := new(TaskGroup)
		for _, networks := range ofTasks {
			tg.Tasks = append(tg.Tasks, &Task{Name: "web", Resources: &Resources{Networks: networks}})
		}
		return tg.validateNetworks()
	}

	must.ErrorContains(t, validate(Networks{{DynamicPorts: []Port{{Label: "http", To: 70000}}}}),
		`Port "http" cannot be mapped to a port (70000) greater than 65535`)
	must.ErrorContains(t, validate(Networks{{DynamicPorts: []Port{{Label: "http", To: -2}}}}),
		`Port "http" cannot be mapped to negative value -2`)
	must.ErrorContains(t, validate(Networks{{DynamicPorts: []Port{{Label: "http"}, {Label: "http"}}}}),
		"Port label http already in use by task web")
	must.ErrorContains(t, validate(Networks{
		{DynamicPorts: []Port{{Label: "http"}}},
		{ReservedPorts: []Port{{Label: "http", Value: 80}}},
	}), "Port label http already in use by task web")

	// The ports of a task are its own.
	http := Networks{{DynamicPorts: []Port{{Label: "http", To: 65535}, {Label: "admin", To: -1}}}}
	must.NoError(t, validate(http, http))
}

func TestTask_Validate_Services_Ports(t *testing.T) {
	ci.Parallel(t)

	validate := func(services ...*Service) error {
		for _, s := range services {
			s.Provider = ServiceProviderConsul
		}
		return validateServices(&Task{Name: "web", Services: services}, Networks{{
			DynamicPorts: []Port{{Label: "bc"}, {Label: "c"}},
		}})
	}

	t.Run("equal joined names", func(t *testing.T) {
		must.NoError(t, validate(&Service{Name: "ab", PortLabel: "c"}, &Service{Name: "a", PortLabel: "bc"}))
		must.ErrorContains(t, validate(&Service{Name: "a", PortLabel: "c"}, &Service{Name: "a", PortLabel: "c"}),
			`service "a" is duplicate`)
	})
	t.Run("numeric port", func(t *testing.T) {
		for _, port := range []string{"99999", "65536", "0", "-1"} {
			must.ErrorContains(t, validate(&Service{Name: "a", PortLabel: port, AddressMode: AddressModeDriver}),
				`service "a" has invalid numeric port `+port)
			must.ErrorContains(t, validate(&Service{Name: "a", Checks: []*ServiceCheck{{
				Name: "alive", Type: ServiceCheckTCP, PortLabel: port, AddressMode: AddressModeDriver,
				Interval: time.Minute, Timeout: time.Minute,
			}}}), `check "alive" has invalid numeric port `+port)
		}
		must.NoError(t, validate(&Service{Name: "a", PortLabel: "65535", AddressMode: AddressModeDriver}))
	})
}

func TestTargets_Validate(t *testing.T) {
	ci.Parallel(t)

	for _, target := range []string{"${attr.kernel.name", "${attr.a}${attr.b}", "${node.unique.nam}"} {
		must.ErrorContains(t, (&Affinity{LTarget: target, RTarget: "linux", Operand: "=", Weight: 50}).Validate(),
			"Target ")
		must.ErrorContains(t, (&Affinity{LTarget: "${attr.a}", RTarget: target, Operand: "=", Weight: 50}).Validate(),
			"Target ")
		must.ErrorContains(t, (&Spread{Attribute: target, Weight: 50}).Validate(), "Target ")
	}
	for _, target := range []string{"${attr.kernel.name}", "${meta.rack}", "${node.pool}", "${device.model}"} {
		must.NoError(t, (&Affinity{LTarget: target, RTarget: "x", Operand: "=", Weight: 50}).Validate())
		must.NoError(t, (&Spread{Attribute: target, Weight: 50}).Validate())
	}
}
