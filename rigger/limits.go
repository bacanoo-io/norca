// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"errors"
	"fmt"
	"time"
)

// Limits bound the work of the engine for one module or stack, so that a
// module written by someone else can't exhaust the host that evaluates it
// (design 12.4). The host sets them.
type Limits struct {
	// ModuleBytes bounds the size of all files of a module.
	ModuleBytes int64
	// FileBytes bounds the size of one file of a module.
	FileBytes int64
	// Resources bounds the number of resources of an evaluated module.
	Resources int
	// Depth bounds the nesting of child modules.
	Depth int
	// Modules bounds the modules of one module or stack, child modules
	// included, each counted as often as it is called: their depth does not
	// bound their number.
	Modules int
	// Duration bounds the time of one evaluation.
	Duration time.Duration
	// Steps bounds the steps of one evaluation: a call of a function, an
	// item of the collection a function returns, an item a for expression
	// or a splat iterates over; for setproduct, format, formatlist and
	// indent each item or character of padding they would make, counted
	// before they make it. The time (Duration) is looked at with each
	// step. An evaluation is that of a module with its child modules, of a
	// stack with its parts and releases, of a test, of the rules of the
	// variables, of the trust blocks of a stack.
	Steps int
	// Settings name the settings of the host that set the limits, for the
	// errors of a limit passed.
	Settings LimitSettings
}

// LimitSettings are the names of the settings of a host that set Limits,
// such as "rigger.evaluation_max_steps of the server configuration"; an
// empty name is left out.
type LimitSettings struct {
	Steps string
}

// DefaultLimits returns the limits the engine uses unless the host sets
// others. They are starting values, to be tuned on the modules converted
// from the packs (design 14).
func DefaultLimits() Limits {
	return Limits{
		ModuleBytes: 16 << 20,
		FileBytes:   1 << 20,
		Resources:   1000,
		Depth:       8,
		Modules:     1000,
		Duration:    30 * time.Second,
		Steps:       1_000_000,
	}
}

func (l Limits) validate() error {
	var errs []error

	if l.ModuleBytes <= 0 {
		errs = append(errs, fmt.Errorf("module bytes %d is not positive", l.ModuleBytes))
	}

	if l.FileBytes <= 0 {
		errs = append(errs, fmt.Errorf("file bytes %d is not positive", l.FileBytes))
	}

	if l.Resources <= 0 {
		errs = append(errs, fmt.Errorf("resources %d is not positive", l.Resources))
	}

	if l.Depth <= 0 {
		errs = append(errs, fmt.Errorf("depth %d is not positive", l.Depth))
	}

	if l.Modules <= 0 {
		errs = append(errs, fmt.Errorf("modules %d is not positive", l.Modules))
	}

	if l.Duration <= 0 {
		errs = append(errs, fmt.Errorf("duration %s is not positive", l.Duration))
	}

	if l.Steps <= 0 {
		errs = append(errs, fmt.Errorf("steps %d is not positive", l.Steps))
	}

	return errors.Join(errs...)
}
