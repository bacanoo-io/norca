// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package rigger is the engine of Rigger, the package manager of Norca.
//
// A host program builds an [Engine] with [New] and gives it, as options, the
// adapters it has: the cluster, the release API, the secret store, its
// storage and the decoder of job specifications (package host), and a
// fetcher of modules (package source). The rigger program is the first host;
// the Norca server embeds the engine later through the same options
// (design, section 12).
//
// The engine keeps no global state, reads no environment variables and no
// files of its own, and reaches the network and the cluster only through
// the adapters it is given (design 12.4).
package rigger

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/oplog"
	"github.com/bacanoo-io/norca/rigger/resource"
	"github.com/bacanoo-io/norca/rigger/source"
)

// ErrInvalidOption is matched (with errors.Is) by the error of [New] when an
// option is invalid.
var ErrInvalidOption = errors.New("rigger: invalid option")

// Engine loads, evaluates, plans and applies modules and stacks. It is safe
// for concurrent use.
//
// An engine needs only the adapters of what it is asked to do: evaluating a
// module needs a job decoder, planning a stack needs the cluster and the
// release API as well.
type Engine struct {
	cluster  host.Cluster
	jobs     host.JobDecoder
	decoder  host.ResourceDecoder
	checker  host.ResourceChecker
	kinds    []resource.Kind
	releases host.Releases
	secrets  host.Secrets
	store    host.Store
	fetcher  source.Fetcher
	clock    host.Clock
	logger   *slog.Logger
	limits   Limits
	// child evaluates the plans in a child process (WithChildEvaluation);
	// nil evaluates in this one.
	child *childEvaluator
	// inspector reports the services of jobs and the owners of service names
	// (WithServiceInspector); nil skips the checks that need it.
	inspector host.ServiceInspector
	// region is the region of a stack whose rigger block names none
	// (WithRegion); empty for global.
	region string
	// pkg is the fetcher of the package a copy of the engine loads a stack
	// from (LoadStackFiles); nil for any other load.
	pkg *packageFetcher
}

// Option configures an [Engine]. An option returns an error when its
// argument is invalid; [New] then fails.
type Option func(*Engine) error

// New returns an engine configured by the options.
//
// Without options the engine logs to the handler of slog.Default(), reads
// the time of the operating system and uses [DefaultLimits]. New returns an error matching
// [ErrInvalidOption] when an option is nil or invalid.
func New(opts ...Option) (*Engine, error) {
	e := &Engine{
		clock:  host.SystemClock{},
		logger: slog.New(oplog.NewHandler(slog.Default().Handler())),
		limits: DefaultLimits(),
	}

	for i, opt := range opts {
		if opt == nil {
			return nil, fmt.Errorf("%w: option %d is nil", ErrInvalidOption, i)
		}

		if err := opt(e); err != nil {
			return nil, err
		}
	}

	return e, nil
}

// WithCluster gives the engine the facts of the cluster.
func WithCluster(c host.Cluster) Option {
	return func(e *Engine) error {
		if c == nil {
			return invalid("cluster")
		}

		e.cluster = c

		return nil
	}
}

// WithJobDecoder gives the engine the decoder of job specifications.
func WithJobDecoder(d host.JobDecoder) Option {
	return func(e *Engine) error {
		if d == nil {
			return invalid("job decoder")
		}

		e.jobs = d

		return nil
	}
}

// WithResourceDecoder gives the engine the decoder of the kinds whose
// specification is a file format of the host (host.ResourceDecoder).
func WithResourceDecoder(d host.ResourceDecoder) Option {
	return func(e *Engine) error {
		if d == nil {
			return invalid("resource decoder")
		}

		e.decoder = d

		return nil
	}
}

// WithResourceChecker gives the engine the check of a resource as the host
// takes it into a release (host.ResourceChecker): every evaluation runs it,
// so validate, render and test refuse what the host's mapping would.
func WithResourceChecker(c host.ResourceChecker) Option {
	return func(e *Engine) error {
		if c == nil {
			return invalid("resource checker")
		}

		e.checker = c

		return nil
	}
}

// WithServiceInspector gives the engine the host's view of the services of
// jobs and the owners of service names (host.ServiceInspector). It is
// optional: without it the plan skips the checks that need it. The inspector
// lives for one plan run, so give a new one to each run if it caches.
func WithServiceInspector(i host.ServiceInspector) Option {
	return func(e *Engine) error {
		if i == nil {
			return invalid("service inspector")
		}

		e.inspector = i

		return nil
	}
}

// WithKinds names the kinds of resources the host applies. A module with
// a resource of another kind is refused wherever it is evaluated (validate,
// render, plan, install), so it fails before an apply does. Without the
// option the engine takes every kind. An empty or repeated kind is invalid.
func WithKinds(kinds ...resource.Kind) Option {
	return func(e *Engine) error {
		if len(kinds) == 0 {
			return fmt.Errorf("%w: no kinds", ErrInvalidOption)
		}

		for i, k := range kinds {
			if k == "" || slices.Contains(kinds[:i], k) {
				return fmt.Errorf("%w: kind %q", ErrInvalidOption, k)
			}
		}

		e.kinds = slices.Clone(kinds)

		return nil
	}
}

// WithReleases gives the engine the release API of the cluster.
func WithReleases(r host.Releases) Option {
	return func(e *Engine) error {
		if r == nil {
			return invalid("releases")
		}

		e.releases = r

		return nil
	}
}

// WithSecrets gives the engine the secret store of the cluster.
func WithSecrets(s host.Secrets) Option {
	return func(e *Engine) error {
		if s == nil {
			return invalid("secrets")
		}

		e.secrets = s

		return nil
	}
}

// WithStore gives the engine the storage of the host. It is reserved: the
// engine does not use it yet (design 12.6), stores nothing through it and
// writes nothing to the .rigger/ directory of a stack. The cache of
// modules is the fetcher's (WithFetcher).
func WithStore(s host.Store) Option {
	return func(e *Engine) error {
		if s == nil {
			return invalid("store")
		}

		e.store = s

		return nil
	}
}

// WithFetcher gives the engine the fetcher of modules and stacks of the
// host (the rigger program's fetch package, or the server's): the engine
// fetches every module of a source through it. Without one, what needs a
// fetch fails with ErrNoFetcher; a stack whose modules are its own needs
// none.
func WithFetcher(f source.Fetcher) Option {
	return func(e *Engine) error {
		if f == nil {
			return invalid("fetcher")
		}

		e.fetcher = f

		return nil
	}
}

// WithClock replaces the clock of the operating system. It is reserved: the
// engine reads no time through it yet (the times of its log are the
// handler's).
func WithClock(c host.Clock) Option {
	return func(e *Engine) error {
		if c == nil {
			return invalid("clock")
		}

		e.clock = c

		return nil
	}
}

// WithLogger sets the logger of the engine. The engine logs with constant
// messages and puts what varies into attributes; it never logs a sensitive
// value, and it returns errors instead of logging them.
//
// The engine wraps the handler of l with [oplog.NewHandler]: its log is a
// tree of operations, and every line carries the IDs of the operation it
// belongs to.
func WithLogger(l *slog.Logger) Option {
	return func(e *Engine) error {
		if l == nil {
			return invalid("logger")
		}

		e.logger = slog.New(oplog.NewHandler(l.Handler()))

		return nil
	}
}

// WithRegion names the region the host runs the stacks in: a stack whose
// rigger block names no region is of this one instead of global. It is the
// region of the stack ([Stack.Region]), of its plan, of rigger.region in the
// stack and its releases and of the digests of its releases; a stack that
// names a region keeps it ([Stack.NamedRegion]). An empty region is invalid.
func WithRegion(region string) Option {
	return func(e *Engine) error {
		if region == "" {
			return fmt.Errorf("%w: an empty region", ErrInvalidOption)
		}

		e.region = region

		return nil
	}
}

// WithLimits replaces [DefaultLimits]. Every limit must be positive.
func WithLimits(l Limits) Option {
	return func(e *Engine) error {
		if err := l.validate(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidOption, err)
		}

		e.limits = l

		return nil
	}
}

func invalid(what string) error {
	return fmt.Errorf("%w: nil %s", ErrInvalidOption, what)
}
