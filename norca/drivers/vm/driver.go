// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package vm is the task driver for virtual machines. It works with any virt.Hypervisor,
// and does not know which one it has.
package vm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/lib/cpustats"
	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	"github.com/bacanoo-io/norca/norca/drivers/shared/eventer"
	"github.com/bacanoo-io/norca/norca/drivers/vm/store"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/plugins/drivers/fsisolation"
	"github.com/bacanoo-io/norca/norca/plugins/shared/hclspec"
)

const pluginName = "vm"

// PluginID is the ID of the driver in the catalog of the plugins.
var PluginID = loader.PluginID{Name: pluginName, PluginType: base.PluginTypeDriver}

// PluginConfig makes the driver for the catalog of the plugins.
var PluginConfig = &loader.InternalPluginConfig{
	Factory: func(ctx context.Context, log hclog.Logger) any { return New(ctx, log, openHost) },
}

var pluginInfo = &base.PluginInfoResponse{
	Type:              base.PluginTypeDriver,
	PluginApiVersions: []string{drivers.ApiVersion010},
	PluginVersion:     "0.1.0",
	Name:              pluginName,
}

var capabilities = &drivers.Capabilities{
	FSIsolation:       fsisolation.Image,
	NetIsolationModes: []drivers.NetIsolationMode{drivers.NetIsolationModeGroup},
	MountConfigs:      drivers.MountConfigSupportNone,
}

var (
	_ drivers.DriverPlugin      = (*Driver)(nil)
	_ drivers.ImagePreparer     = (*Driver)(nil)
	_ drivers.ReadinessReporter = (*Driver)(nil)
	_ drivers.LeftoverStopper   = (*Driver)(nil)
	_ drivers.StrayStopper      = (*Driver)(nil)
	_ drivers.ConsoleOpener     = (*Driver)(nil)
)

// openFunc returns the host. It does not need a hypervisor that answers.
type openFunc func(c *Config, log hclog.Logger) (*Host, error)

// Host is what the driver needs of the computer that it runs on. It is there also while the
// daemon of the hypervisor is away: after a restart of the agent the cards of the VMs that run
// have to be served, and a guest that was ready still is.
type Host struct {
	Hypervisor virt.Hypervisor
	Disks      virt.DiskFormat
	Network    virt.HostNetwork

	// RunDir has a directory for each allocation with a VM. It outlives the agent, and does
	// not have to outlive the host.
	RunDir string

	// Group returns the group of the user that runs the VMs, or -1 if there is none. It can
	// need a hypervisor that answers.
	Group func(ctx context.Context) (int, error)

	// Close ends the connections to the host, and no VM. It can be nil.
	Close func()
}

// disks is what the driver needs of store.Store.
type disks interface {
	Image(ctx context.Context, r *store.ImageRequest) error
	Release(owner string)
	NewRootDisk(ctx context.Context, owner, digest, pool string, size int64) (store.RootDisk, error)
	RemoveRootDisk(owner string) error
	Strays(known func(owner string) bool) []string
	Space() []store.PoolSpace
	Close() error
}

// times are how long the driver waits.
type times struct {
	call      time.Duration // the limit of a call to the host that is quick
	agent     time.Duration // the limit of a call to the guest agent
	start     time.Duration // the limit of a step of a start
	console   time.Duration // the limit of opening a console, which holds up a stop of the VM
	output    time.Duration // how long the last output of a console may take to get into the log
	clean     time.Duration // the limit of what follows a VM that ended
	image     time.Duration // how long a start waits for the pools after the agent began
	again     time.Duration // before something that failed is tried again
	listAgain time.Duration // before the second list after a new connection
	list      time.Duration // between two lists, two fingerprints, and two tries to tidy up
	look      time.Duration // between two looks at a guest that is to change soon
	press     time.Duration // before the guest is asked to shut down again
}

var defaultTimes = times{
	call:      10 * time.Second,
	agent:     3 * time.Second,
	start:     2 * time.Minute,
	console:   2 * time.Second,
	output:    3 * time.Second,
	clean:     30 * time.Second,
	image:     time.Minute,
	again:     5 * time.Second,
	listAgain: 3 * time.Second,
	list:      30 * time.Second,
	look:      time.Second,
	press:     5 * time.Second,
}

// maxStarts is how many VMs start at the same time. More of them hold up each other, and
// the calls for the guests that run.
const maxStarts = 2

// Driver runs tasks as VMs.
type Driver struct {
	drivers.DriverSignalTaskNotSupported
	drivers.DriverExecTaskNotSupported

	ctx    context.Context // ends with the agent. The VMs go on
	log    hclog.Logger
	open   openFunc
	times  times
	starts chan struct{} // has a value for each VM that starts now

	// Tests replace these.
	runningVMs func() ([]virt.VMID, error) // of this host, without a question to the hypervisor
	openDisks  func(c *Config, h *Host, group int, log hclog.Logger) (disks, error)
	resolvers  func() (servers, search []string)
	step       func(name string) error // called before each step of a start
	openLog    func(path string) (io.WriteCloser, error)

	work sync.WaitGroup // what runs until ctx ends
	dirs sync.Mutex     // for making and removing the directory of an allocation

	mu       sync.Mutex // never held during a call to the host
	config   *Config    // nil while the driver is off
	compute  cpustats.Compute
	events   *eventer.Eventer
	host     *Host
	disks    disks
	group    int                   // of the user that runs the VMs. It is there with disks
	problem  error                 // why host or disks are not there yet
	hostOpen chan struct{}         // closed when host is there
	allOpen  chan struct{}         // closed when disks are there too
	known    *virt.Capabilities    // the last answer of the hypervisor
	tasks    map[string]*task      // by the ID of the task
	remains  map[virt.VMID]*remain // of VMs that ended, and could not be taken away yet
	busy     map[virt.VMID]chan struct{}
	allKnown bool // the client has given the driver all tasks that it knows, see NodeVMs
	notes    []string
}

// New returns a driver that is off until SetConfig turns it on. It calls open then, and
// again as long as open returns an error. When ctx ends, the driver lets go of the host.
func New(ctx context.Context, log hclog.Logger, open openFunc) *Driver {
	return &Driver{
		ctx:        ctx,
		log:        log.Named(pluginName),
		open:       open,
		times:      defaultTimes,
		starts:     make(chan struct{}, maxStarts),
		openDisks:  openStore,
		runningVMs: runningVMs,
		resolvers:  hostResolvers,
		step:       func(string) error { return nil },
		openLog:    fifo.TryOpenWriter,
		hostOpen:   make(chan struct{}),
		allOpen:    make(chan struct{}),
		tasks:      map[string]*task{},
		remains:    map[virt.VMID]*remain{},
		busy:       map[virt.VMID]chan struct{}{},
	}
}

func openStore(c *Config, h *Host, group int, log hclog.Logger) (disks, error) {
	dir := filepath.Join(c.StateDir, "vm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s, err := store.Open(c.storePools(), store.CacheConfig(c.ImageCache), dir, group, h.Disks, log)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (d *Driver) PluginInfo() (*base.PluginInfoResponse, error) { return pluginInfo, nil }

func (d *Driver) ConfigSchema() (*hclspec.Spec, error) { return configSpec, nil }

func (d *Driver) TaskConfigSchema() (*hclspec.Spec, error) { return taskSpec, nil }

func (d *Driver) Capabilities() (*drivers.Capabilities, error) { return capabilities, nil }

// SetConfig turns the driver on, if the config says so. It does not wait for the host.
func (d *Driver) SetConfig(c *base.Config) error {
	var config Config
	if len(c.PluginConfig) > 0 {
		if err := base.MsgPackDecode(c.PluginConfig, &config); err != nil {
			return err
		}
	}
	if !config.Enabled {
		return nil
	}
	if err := config.validate(); err != nil {
		return err
	}
	if c.AgentConfig == nil || c.AgentConfig.Driver == nil {
		return nil // somebody only looks at the plugin
	}
	config.NodeID = c.AgentConfig.Driver.NodeID
	config.StateDir = c.AgentConfig.Driver.StateDir
	if config.NodeID == "" || config.StateDir == "" {
		return errors.New("the client did not say which node this is, and where its state is")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.compute = c.AgentConfig.Compute()
	if d.config != nil {
		return nil // another config needs a restart of the agent
	}
	d.config = &config
	d.events = eventer.NewEventer(d.ctx, d.log)
	d.work.Go(d.run)
	return nil
}

// isOn reports whether the config has turned the driver on.
func (d *Driver) isOn() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.config != nil
}

// run opens the host and then the disks, and closes them when the agent ends.
func (d *Driver) run() {
	if !d.untilDone(d.openHost) {
		return
	}
	d.work.Go(d.watch)
	d.work.Go(d.tidy)
	d.untilDone(d.openAll)
	<-d.ctx.Done()

	d.mu.Lock()
	host, disks := d.host, d.disks
	d.mu.Unlock()
	if disks != nil {
		if err := disks.Close(); err != nil {
			d.log.Warn("the pools are not closed", "error", err)
		}
	}
	if host.Close != nil {
		host.Close()
	}
}

// untilDone calls f until it returns no error. It returns false if the agent ends before.
func (d *Driver) untilDone(f func() error) bool {
	for {
		err := f()
		d.mu.Lock()
		isNew := err != nil && (d.problem == nil || d.problem.Error() != err.Error())
		d.problem = err
		d.mu.Unlock()
		if err == nil {
			return true
		}
		if isNew {
			d.log.Error("no VM can start here now", "error", err)
		}
		if !d.pause(d.times.again) {
			return false
		}
	}
}

func (d *Driver) openHost() error {
	d.mu.Lock()
	config := *d.config
	d.mu.Unlock()
	host, err := d.open(&config, d.log)
	if err != nil {
		return err
	}
	if err := makeRunDir(host.RunDir); err != nil {
		if host.Close != nil {
			host.Close()
		}
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.host = host
	close(d.hostOpen)
	return nil
}

func (d *Driver) openAll() error {
	d.mu.Lock()
	config, host := *d.config, d.host
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(d.ctx, d.times.call)
	defer cancel()
	group, err := host.Group(ctx)
	if err != nil {
		return fmt.Errorf("the user of the VMs is not known: %w", err)
	}
	disks, err := d.openDisks(&config, host, group, d.log)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.disks, d.group = disks, group
	close(d.allOpen)
	return nil
}

// awaitOpen waits until the host is there, and with the disks too. The error can be
// repaired, by an operator or by time.
func (d *Driver) awaitOpen(ctx context.Context, open <-chan struct{}) (*Host, disks, error) {
	if !d.isOn() {
		return nil, nil, errors.New("the VM driver is not enabled on this node")
	}
	select {
	case <-open:
	default:
		select {
		case <-open:
		case <-ctx.Done():
			d.mu.Lock()
			problem := d.problem
			d.mu.Unlock()
			if problem == nil {
				problem = errors.New("the VM driver is still opening the hypervisor and the pools")
			}
			return nil, nil, retry(problem)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.host, d.disks, nil
}

// pause waits, and returns false if the agent ends before.
func (d *Driver) pause(t time.Duration) bool {
	timer := time.NewTimer(t)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-d.ctx.Done():
		return false
	}
}

// retry marks an error of the host: a new start can work, here or on another node. An error
// that has a mark already keeps it.
func retry(err error) error {
	if marked := structs.Recoverable(nil); err == nil || errors.As(err, &marked) {
		return err
	}
	return structs.NewRecoverableError(err, true)
}

// TaskEvents returns the events of all tasks.
func (d *Driver) TaskEvents(ctx context.Context) (<-chan *drivers.TaskEvent, error) {
	d.mu.Lock()
	events := d.events
	d.mu.Unlock()
	if events != nil {
		return events.TaskEvents(ctx)
	}
	// There are no events, but a closed channel would mean that they can be missing.
	none := make(chan *drivers.TaskEvent)
	context.AfterFunc(ctx, func() { close(none) })
	return none, nil
}

// tell sends an event of a task to the user. It has nothing secret in it.
func (d *Driver) tell(cfg *drivers.TaskConfig, message string) {
	err := d.events.EmitEvent(&drivers.TaskEvent{
		TaskID: cfg.ID, TaskName: cfg.Name, AllocID: cfg.AllocID, Timestamp: time.Now(), Message: message,
	})
	if err != nil {
		d.log.Warn("an event of a task is lost", "alloc_id", cfg.AllocID, "task", cfg.Name, "error", err)
	}
}
