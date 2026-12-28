// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	mrand "math/rand"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/consul-template/signals"
	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	ti "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/mtlsproxy"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The files of the native mTLS hook, in the mtls directory of the task's
// secrets directory, and the environment variables naming them. They match
// the constants of the api/mtls package.
const (
	mtlsDir      = "mtls"
	mtlsCertFile = "cert.pem"
	mtlsKeyFile  = "key.pem"
	mtlsCAFile   = "bundle.pem"

	// The link certificate of a task whose group has an mtls service with
	// link: the leaf and the link CA intermediate, its key, and the link
	// root (the trust bundle of region links).
	mtlsLinkCertFile = "link-cert.pem"
	mtlsLinkKeyFile  = "link-key.pem"
	mtlsLinkCAFile   = "link-bundle.pem"

	// The certificates and their keys are written as sets of files
	// (mtlsproxy.FileSetWriter), so a reader that reloads on every file
	// moved into the directory, like Envoy's watched_directory, never reads
	// a key with the certificate of another one.
	mtlsCertSet = "cert"
	mtlsLinkSet = "link"

	envMTLSCertFile = "NORCA_MTLS_CERT_FILE"
	envMTLSKeyFile  = "NORCA_MTLS_KEY_FILE"
	envMTLSCAFile   = "NORCA_MTLS_CA_FILE"
	envMTLSSPIFFEID = "NORCA_MTLS_SPIFFE_ID"
)

var (
	// mtlsRetryMin and mtlsRetryMax bound the backoff between failed
	// requests.
	mtlsRetryMin = time.Second
	mtlsRetryMax = 30 * time.Second

	// mtlsRootsWait is the maximum duration of a blocking query on the
	// trust bundle.
	mtlsRootsWait = 5 * time.Minute

	// mtlsChangeCoalesce and mtlsChangeSplay delay the change mode after new
	// files were written: changes within the delay (a renewal and a new CA
	// at once) lead to one restart or signal, and the random splay spreads
	// the tasks of a node that learn about a new CA at the same moment.
	mtlsChangeCoalesce = time.Second
	mtlsChangeSplay    = 5 * time.Second

	// mtlsChangeMaxWait bounds how long the change mode waits for the
	// re-issued certificate after a CA rotation, and mtlsChangePoll how often
	// it checks.
	mtlsChangeMaxWait = 2 * time.Minute
	mtlsChangePoll    = 250 * time.Millisecond
)

// mtlsChange is a set of changed mTLS files.
type mtlsChange uint8

const (
	// mtlsChangeCert: a new workload certificate and key.
	mtlsChangeCert mtlsChange = 1 << iota

	// mtlsChangeBundle: a trust bundle with a CA the previous one didn't
	// have. Removing a retired CA is not a change the task must react to.
	mtlsChangeBundle
)

// String returns the task event message of the changes.
func (c mtlsChange) String() string {
	switch c {
	case mtlsChangeCert:
		return "mTLS certificate renewed"
	case mtlsChangeBundle:
		return "mTLS trust bundle rotated"
	default:
		return "mTLS certificate renewed and trust bundle rotated"
	}
}

// mtlsHook gets a short-lived workload certificate for tasks of task groups
// with an mtls service, writes it with its key and the trust bundle into the
// secrets directory, renews it after two thirds of its lifetime, and
// re-issues it when the CA of the region rotates or an in-place update
// changes the DNS names of the group's certificate. The key pair is generated
// here; only the CSR is sent to the servers. After writing a new certificate
// or a bundle with a new CA, it applies the change mode of the app mode mtls
// services of the task (noop, signal or restart) to the running task.
//
// A task whose group has an app mode mtls service with link also gets a link
// certificate for region links (link-cert.pem with the chain, link-key.pem,
// link-bundle.pem with the link root), renewed like the workload certificate
// and written with the same change mode. The task doesn't start without it:
// the prestart waits while the link CA of the region is not installed. A
// failed renewal of the link certificate is retried with a backoff and never
// holds up the workload certificate.
type mtlsHook struct {
	alloc     *structs.Allocation
	taskName  string
	taskUser  func() string
	rpc       config.RPCer
	region    string
	nodeKey   string
	events    eventEmitter
	lifecycle ti.TaskLifecycle
	logger    log.Logger

	lock sync.Mutex
	dir  string
	// files writes the files of dir; see fileWriter.
	files      *mtlsproxy.FileSetWriter
	cancel     context.CancelFunc
	cert       *mtlsIssued
	rootIdx    uint64
	activeRoot string

	// link is the current link certificate, nil while the task has none.
	// After a failed request of the renewal loop, the next one waits until
	// linkRetryAt, linkBackoff after the failure; linkFailing is set until a
	// request succeeds, so a failure is reported once.
	link        *mtlsIssued
	linkRetryAt time.Time
	linkBackoff time.Duration
	linkFailing bool

	// names are the DNS names of the certificate of the task group of the
	// latest allocation (structs.MTLSGroupDNSNames), and wantLink whether
	// the group of the latest allocation gets a link certificate. They have
	// their own lock: Update must not wait for the lock above, which a
	// prestart or a renewal holds during its requests. When an update
	// changes the names or adds the first link service, Update wakes up the
	// renewal loop through wakeCh. The lock order is lock, then namesLock.
	namesLock sync.Mutex
	names     []string
	wantLink  bool
	wakeCh    chan struct{}

	// changeLock guards the change mode state: the actions for a new
	// certificate and a new CA (updated with the allocation), and the
	// changes not applied yet. changeCh wakes up applyChanges.
	changeLock     sync.Mutex
	onCert         structs.MTLSChangeAction
	onBundle       structs.MTLSChangeAction
	pendingChanges mtlsChange
	changeCh       chan struct{}
	changeCoalesce time.Duration
	changeSplay    time.Duration

	// reissuing is set while the certificate is re-issued after a CA
	// rotation: the change mode waits for it, so the task is restarted or
	// signaled once, with both new files.
	reissuing atomic.Bool

	// rbacLock guards the writer of the Envoy RBAC file of the envoy_rbac
	// services of the group (secrets/mtls/rbac.json). It is never held
	// together with lock, nor while waiting for the servers, so Update
	// doesn't wait for the prestart.
	rbacLock sync.Mutex
	// rbacDir is the mtls directory, set by the prestart and cleared when
	// the hook stops: only a started task gets the file.
	rbacDir string
	// rbacServices are the envoy_rbac services of the latest allocation.
	rbacServices []mtlsproxy.RBACService
	rbac         *mtlsproxy.RBACWriter
	// rbacStarting is set while the prestart starts the writer.
	rbacStarting bool
}

// eventEmitter is the part of the task runner the hook uses.
type eventEmitter interface {
	EmitEvent(*structs.TaskEvent)
}

// mtlsIssued describes the current certificate.
type mtlsIssued struct {
	rootID    string
	spiffeID  string
	notBefore time.Time
	notAfter  time.Time

	// dnsNames are the DNS names of the group when the certificate was
	// requested, or those a restored certificate holds. Recording the
	// requested names keeps a lagging server from causing a re-issue loop.
	dnsNames []string
}

type mtlsHookConfig struct {
	alloc     *structs.Allocation
	task      *structs.Task
	rpc       config.RPCer
	region    string
	nodeKey   string
	events    eventEmitter
	lifecycle ti.TaskLifecycle
	logger    log.Logger

	// taskUser is the user the task runs as (TaskRunner.taskUser)
	taskUser func() string
}

func newMTLSHook(c *mtlsHookConfig) *mtlsHook {
	h := &mtlsHook{
		alloc:     c.alloc,
		taskName:  c.task.Name,
		taskUser:  c.taskUser,
		rpc:       c.rpc,
		region:    c.region,
		nodeKey:   c.nodeKey,
		events:    c.events,
		lifecycle: c.lifecycle,
		names:     mtlsAllocDNSNames(c.alloc, c.region),
		wantLink:  mtlsAllocLink(c.alloc),
		wakeCh:    make(chan struct{}, 1),
		changeCh:  make(chan struct{}, 1),

		changeCoalesce: mtlsChangeCoalesce,
		changeSplay:    mtlsChangeSplay,

		rbacServices: mtlsRBACServices(c.alloc, c.region),
	}
	h.logger = c.logger.Named(h.Name())
	h.setChangeActions(c.alloc)
	return h
}

// mtlsAllocDNSNames returns the DNS names the servers write into the
// certificate of the task group of an allocation (MTLS.SignCertificate).
func mtlsAllocDNSNames(alloc *structs.Allocation, region string) []string {
	if alloc == nil || alloc.Job == nil {
		return nil
	}
	tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if tg == nil {
		return nil
	}
	return structs.MTLSGroupDNSNames(tg.MTLSServices(), alloc.Namespace, region)
}

// mtlsAllocLink returns whether the tasks of the task group of an allocation
// get a link certificate (structs.TaskGroup.MTLSLink).
func mtlsAllocLink(alloc *structs.Allocation) bool {
	if alloc == nil || alloc.Job == nil {
		return false
	}
	return alloc.Job.LookupTaskGroup(alloc.TaskGroup).MTLSLink()
}

// mtlsRBACServices returns the services of the Envoy RBAC file of the task
// group of an allocation: its app mode mtls services with envoy_rbac, sorted
// and without duplicates. Services whose name is interpolated at runtime are
// left out, like in the certificate.
func mtlsRBACServices(alloc *structs.Allocation, region string) []mtlsproxy.RBACService {
	if alloc == nil || alloc.Job == nil {
		return nil
	}
	var out []mtlsproxy.RBACService
	for _, s := range alloc.Job.LookupTaskGroup(alloc.TaskGroup).MTLSServices() {
		if !s.MTLS.EnvoyRBAC || s.MTLS.IsSidecar() || !structs.IsValidMTLSServiceName(s.Name) {
			continue
		}
		out = append(out, mtlsproxy.RBACService{
			Namespace: alloc.Namespace,
			Service:   s.Name,
			SNI:       mtlsproxy.ServiceName(s.Name, alloc.Namespace, region),
		})
	}
	slices.SortFunc(out, func(a, b mtlsproxy.RBACService) int { return strings.Compare(a.Service, b.Service) })
	return slices.Compact(out)
}

// setChangeActions reads the change modes of the task from the job of the
// allocation.
func (h *mtlsHook) setChangeActions(alloc *structs.Allocation) {
	var cert, bundle structs.MTLSChangeAction
	if alloc != nil && alloc.Job != nil {
		if tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup); tg != nil {
			cert, bundle = tg.MTLSChangeActions(tg.LookupTask(h.taskName))
		}
	}
	h.changeLock.Lock()
	defer h.changeLock.Unlock()
	h.onCert, h.onBundle = cert, bundle
}

func (*mtlsHook) Name() string {
	return "mtls"
}

// Prestart writes the workload certificate, then the Envoy RBAC file when the
// group has envoy_rbac services: the Envoy of the task needs it when it loads
// its listener.
func (h *mtlsHook) Prestart(ctx context.Context, req *interfaces.TaskPrestartRequest, resp *interfaces.TaskPrestartResponse) error {
	if err := h.prestartCertificate(ctx, req, resp); err != nil {
		return err
	}
	return h.startRBAC(ctx, filepath.Join(req.TaskDir.SecretsDir, mtlsDir))
}

// prestartCertificate writes the workload certificate and the trust bundle,
// and starts the renewal loop.
func (h *mtlsHook) prestartCertificate(ctx context.Context, req *interfaces.TaskPrestartRequest, resp *interfaces.TaskPrestartResponse) error {
	h.lock.Lock()
	defer h.lock.Unlock()

	h.dir = filepath.Join(req.TaskDir.SecretsDir, mtlsDir)
	dir, err := taskfs.MkdirAll(mtlsAllocDir(h.dir), h.dir, 0o755)
	if err != nil {
		return fmt.Errorf("failed to create the mtls directory: %w", err)
	}
	_ = dir.Close()

	// A task restored after a client restart is still running with the
	// files it read when it started, so new files are a change for it.
	// Otherwise the task is about to start and reads the current files.
	restored := h.lifecycle != nil && h.lifecycle.IsRunning()
	var changes mtlsChange

	// A restarted task keeps a certificate that is still valid; the renewal
	// loop is already running.
	if h.cert == nil || !time.Now().Before(h.renewAt(h.cert)) {
		roots, err := h.fetchRoots(ctx, 0, false)
		if err != nil {
			return err
		}
		added, err := h.writeBundle(roots)
		if err != nil {
			return err
		}
		if added {
			changes |= mtlsChangeBundle
		}
		h.rootIdx = roots.Index
		h.activeRoot = roots.ActiveRootID

		// After a client restart, keep the certificate the task uses
		// while it is valid, signed by the active CA and requested for
		// the DNS names of the group.
		if h.cert == nil {
			h.cert = h.loadCert(roots)
		}
		if h.cert == nil || !time.Now().Before(h.renewAt(h.cert)) ||
			h.cert.rootID != roots.ActiveRootID || h.namesStale() {
			if err := h.issueWithRetry(ctx); err != nil {
				return err
			}
			changes |= mtlsChangeCert
		}
	}

	linkChanges, err := h.prestartLink(ctx, restored)
	if err != nil {
		return err
	}
	changes |= linkChanges

	if restored {
		if changes != 0 {
			h.changed(changes)
		}
	} else {
		h.changeLock.Lock()
		h.pendingChanges = 0
		h.changeLock.Unlock()
	}

	if h.cancel == nil {
		loopCtx, cancel := context.WithCancel(context.Background())
		h.cancel = cancel
		go h.run(loopCtx)
		go h.applyChanges(loopCtx)
	}

	inTask := filepath.Join(req.TaskEnv.EnvMap[taskenv.SecretsDir], mtlsDir)
	resp.Env = map[string]string{
		envMTLSCertFile: filepath.Join(inTask, mtlsCertFile),
		envMTLSKeyFile:  filepath.Join(inTask, mtlsKeyFile),
		envMTLSCAFile:   filepath.Join(inTask, mtlsCAFile),
		envMTLSSPIFFEID: h.cert.spiffeID,
	}
	return nil
}

// prestartLink writes the link certificate of a task whose group has a link
// service, waiting like for the workload certificate while the link CA of
// the region is not installed: the task's Envoy can't load without the
// files. A restored task keeps a valid link certificate on disk, and a task
// that restarts keeps its current one. It returns the changed files. A task
// whose group has no link service (any more) has no link certificate; when
// it starts, the files of an earlier one are removed, while a restored task,
// still running, keeps them. The caller holds the lock.
func (h *mtlsHook) prestartLink(ctx context.Context, restored bool) (mtlsChange, error) {
	if !h.wantsLink() {
		h.dropLink(restored)
		return 0, nil
	}
	if h.link == nil {
		h.link = h.loadLink()
	}
	if h.link != nil && time.Now().Before(h.renewAt(h.link)) {
		return 0, nil
	}
	// An in-place update may remove the last link service while the
	// prestart waits, for example for the link CA: the servers, which get
	// the update before the hook, then refuse the request with a 409, which
	// is retried. Each attempt checks first, and a failed one again, whether
	// the task still gets a link certificate; if not, the prestart goes on
	// without one.
	var added, dropped bool
	err := h.retryLocked(ctx, "an mTLS link certificate", func() error {
		if !h.wantsLink() {
			dropped = true
			return nil
		}
		var err error
		added, err = h.issueLink()
		if err != nil && !h.wantsLink() {
			dropped = true
			return nil
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	if dropped {
		h.logger.Info("the task group no longer has a link service, starting without the mTLS link certificate")
		h.dropLink(restored)
		return 0, nil
	}
	h.linkRetryAt, h.linkBackoff, h.linkFailing = time.Time{}, 0, false
	changes := mtlsChangeCert
	if added {
		changes |= mtlsChangeBundle
	}
	return changes, nil
}

// dropLink forgets the link certificate of a task whose group has no link
// service. A task that starts loses the files of an earlier one; a restored
// task, still running, keeps them. The caller holds the lock.
func (h *mtlsHook) dropLink(restored bool) {
	h.link = nil
	h.linkRetryAt, h.linkBackoff, h.linkFailing = time.Time{}, 0, false
	if !restored {
		h.removeLinkFiles()
	}
}

// removeLinkFiles removes the link files of an earlier link certificate,
// with the versions of the link certificate and its key. The caller holds
// the lock.
func (h *mtlsHook) removeLinkFiles() {
	if err := h.fileWriter().Remove(mtlsLinkSet, mtlsLinkCertFile, mtlsLinkKeyFile); err != nil {
		h.logger.Warn("failed to remove the files of the former link certificate", "error", err)
	}
	if err := taskfs.RemoveAll(mtlsAllocDir(h.dir), filepath.Join(h.dir, mtlsLinkCAFile)); err != nil {
		h.logger.Warn("failed to remove a file of the former link certificate", "file", mtlsLinkCAFile, "error", err)
	}
}

// wantsLink returns whether the task group of the latest allocation gets a
// link certificate.
func (h *mtlsHook) wantsLink() bool {
	h.namesLock.Lock()
	defer h.namesLock.Unlock()
	return h.wantLink
}

// startRBAC starts the writer of the Envoy RBAC file in dir when the group
// has envoy_rbac services and no writer runs (a restarted task keeps its
// writer), and returns when the file is written. The writer waits for the
// first intentions without the locks of the hook: an update arriving in the
// meantime records its services, which are passed on here.
func (h *mtlsHook) startRBAC(ctx context.Context, dir string) error {
	h.rbacLock.Lock()
	h.rbacDir = dir
	if h.rbac != nil || h.rbacStarting || len(h.rbacServices) == 0 {
		h.rbacLock.Unlock()
		return nil
	}
	h.rbacStarting = true
	services := h.rbacServices
	w := h.newRBACWriter(dir, services)
	h.rbacLock.Unlock()

	err := w.Start(ctx)

	h.rbacLock.Lock()
	defer h.rbacLock.Unlock()
	h.rbacStarting = false
	if err != nil {
		return structs.NewRecoverableError(fmt.Errorf("failed to write the Envoy RBAC file: %w", err), true)
	}
	if h.rbacDir == "" {
		// the hook was stopped during the start
		w.Stop()
		return nil
	}
	h.rbac = w
	if !slices.Equal(services, h.rbacServices) {
		w.SetServices(h.rbacServices)
	}
	return nil
}

// updateRBAC passes the envoy_rbac services of an updated allocation to the
// writer of the RBAC file. When the group of a started task gets its first
// envoy_rbac service, it starts the writer and writes the file before it
// returns, without waiting for the servers (the templates of the task,
// updated after this hook, may refer to the file): the file denies every
// connection until the intentions are read.
func (h *mtlsHook) updateRBAC(services []mtlsproxy.RBACService) error {
	h.rbacLock.Lock()
	defer h.rbacLock.Unlock()
	h.rbacServices = services
	switch {
	case h.rbac != nil:
		h.rbac.SetServices(services)
		return nil
	case h.rbacStarting || h.rbacDir == "" || len(services) == 0:
		// the prestart starts the writer, or passes the services to the
		// writer it starts
		return nil
	}

	w := h.newRBACWriter(h.rbacDir, services)
	noWait, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Start(noWait); err != nil {
		return fmt.Errorf("failed to write the Envoy RBAC file: %w", err)
	}
	h.rbac = w
	return nil
}

// newRBACWriter returns the writer of the RBAC file in dir. The intentions
// are those of the namespace of the allocation, read with the node secret.
func (h *mtlsHook) newRBACWriter(dir string, services []mtlsproxy.RBACService) *mtlsproxy.RBACWriter {
	return mtlsproxy.NewRBACWriter(mtlsproxy.RBACWriterConfig{
		Logger:     h.logger,
		RPC:        h.rpc.RPC,
		NodeSecret: func() string { return h.nodeKey },
		Region:     h.region,
		Namespace:  h.alloc.Namespace,
		Writer:     &mtlsproxy.Writer{Dir: dir, AllocDir: mtlsAllocDir(dir), User: h.user(), Logger: h.logger},
		Services:   services,
	})
}

// Stop ends the renewal loop.
func (h *mtlsHook) Stop(context.Context, *interfaces.TaskStopRequest, *interfaces.TaskStopResponse) error {
	h.stop()
	return nil
}

// Shutdown ends the renewal loop when the client shuts down.
func (h *mtlsHook) Shutdown() {
	h.stop()
}

// Update picks up changed change modes of an in-place job update. When the
// update changes the DNS names of the group's certificate (a service was
// added or renamed), the renewal loop gets a new certificate at once instead
// of at the next renewal: peers that dial a new name refuse the current one.
// When it adds the first link service of the group, the renewal loop gets the
// link certificate; when it removes the last one, the loop no longer renews
// it and the files stay until the task starts again. The envoy_rbac services
// of the update go to the Envoy RBAC file.
func (h *mtlsHook) Update(_ context.Context, req *interfaces.TaskUpdateRequest, _ *interfaces.TaskUpdateResponse) error {
	h.setChangeActions(req.Alloc)
	var rbacErr error
	hasJob := req.Alloc != nil && req.Alloc.Job != nil
	if hasJob {
		rbacErr = h.updateRBAC(mtlsRBACServices(req.Alloc, h.region))
	}

	names := mtlsAllocDNSNames(req.Alloc, h.region)
	link := mtlsAllocLink(req.Alloc)
	h.namesLock.Lock()
	changed := len(names) > 0 && !slices.Equal(h.names, names)
	h.names = names
	linkAdded := hasJob && link && !h.wantLink
	if hasJob {
		h.wantLink = link
	}
	h.namesLock.Unlock()

	// The renewal loop compares the names with those of the current
	// certificate, and requests a link certificate the task lacks. Before
	// the loop runs, the prestart does: the wake-up waits in the channel and
	// finds nothing left to do.
	if changed {
		h.logger.Info("the DNS names of the task group changed, re-issuing the mTLS certificate")
	}
	if linkAdded {
		h.logger.Info("the task group got a link service, requesting the mTLS link certificate")
	}
	if changed || linkAdded {
		select {
		case h.wakeCh <- struct{}{}:
		default:
		}
	}
	return rbacErr
}

// groupNames returns the DNS names of the certificate of the task group of
// the latest allocation.
func (h *mtlsHook) groupNames() []string {
	h.namesLock.Lock()
	defer h.namesLock.Unlock()
	return h.names
}

// namesStale returns whether the current certificate was requested for other
// DNS names than the group of the latest allocation has. A group left without
// a valid mtls service name gets no certificate from the servers; its current
// one stays until it expires. The caller holds the lock.
func (h *mtlsHook) namesStale() bool {
	if h.cert == nil {
		return false
	}
	names := h.groupNames()
	return len(names) > 0 && !slices.Equal(h.cert.dnsNames, names)
}

// stop ends the renewal loop and the writer of the RBAC file; the files stay
// in place.
func (h *mtlsHook) stop() {
	h.lock.Lock()
	if h.cancel != nil {
		h.cancel()
		h.cancel = nil
	}
	h.lock.Unlock()

	h.rbacLock.Lock()
	w := h.rbac
	h.rbac = nil
	h.rbacDir = ""
	h.rbacLock.Unlock()
	if w != nil {
		w.Stop()
	}
}

// renewAt returns when a certificate is renewed: after two thirds of its
// lifetime, a little earlier for a random share of up to 5% of the lifetime,
// so the certificates of many tasks don't renew at once.
func (h *mtlsHook) renewAt(cert *mtlsIssued) time.Time {
	return mtlsRenewTime(cert.notBefore, cert.notAfter, cert.spiffeID+h.alloc.ID+h.taskName)
}

// mtlsRenewTime computes the renewal time of a certificate. The jitter is
// derived from seed, so it is stable across calls.
func mtlsRenewTime(notBefore, notAfter time.Time, seed string) time.Time {
	lifetime := notAfter.Sub(notBefore)
	var sum uint64
	for _, c := range seed {
		sum = sum*31 + uint64(c)
	}
	jitter := time.Duration(float64(lifetime) * 0.05 * float64(sum%1000) / 1000)
	return notBefore.Add(lifetime*2/3 - jitter)
}

// run renews the certificates and follows the trust bundle until stopped. A
// workload certificate whose DNS names are stale is renewed at once, and
// again after a failure, like one whose renewal is due. The link certificate
// is requested when its renewal is due, or at once when the task lacks one;
// a failed request is tried again with a backoff.
func (h *mtlsHook) run(ctx context.Context) {
	rotated := make(chan struct{}, 1)
	go h.watchRoots(ctx, rotated)

	for {
		h.lock.Lock()
		wait := h.nextIssue(time.Now())
		h.lock.Unlock()

		timer := time.NewTimer(wait)
		rotation := false
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-h.wakeCh:
			// Update changed the names or added a link service: compute
			// the wait again.
			timer.Stop()
			continue
		case <-timer.C:
		case <-rotated:
			timer.Stop()
			// Spread the re-issuance of all tasks after a CA rotation.
			delay := time.Duration(mrand.Int63n(int64(5 * time.Second)))
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			// A renewal in the meantime may have used the new CA.
			h.lock.Lock()
			current := h.cert != nil && h.cert.rootID == h.activeRoot
			h.lock.Unlock()
			if current {
				h.reissuing.Store(false)
				continue
			}
			rotation = true
		}

		h.lock.Lock()
		now := time.Now()
		renewCert := rotation || h.certDue(now)
		var err error
		if renewCert {
			err = h.issueWithRetry(ctx)
		}
		var linkChanges mtlsChange
		if ctx.Err() == nil && h.linkDue(time.Now()) {
			linkChanges = h.renewLink(time.Now())
		}
		h.lock.Unlock()
		if linkChanges != 0 {
			h.changed(linkChanges)
		}
		if !renewCert {
			continue
		}
		if err == nil {
			h.changed(mtlsChangeCert)
		}
		h.reissuing.Store(false)
		if err != nil && ctx.Err() == nil {
			h.logger.Error("failed to renew the mTLS certificate", "error", err)
			h.events.EmitEvent(structs.NewTaskEvent(structs.TaskHookFailed).
				SetDisplayMessage(fmt.Sprintf("Failed to renew the mTLS certificate: %s", mtlsErrorMessage(err))))
			// Try again later: the current certificate stays valid
			// for a third of its lifetime.
			select {
			case <-ctx.Done():
				return
			case <-time.After(mtlsRetryMax):
			}
		}
	}
}

// nextIssue returns how long the renewal loop waits before it requests a
// certificate: the workload certificate at its renewal time, or at once when
// its DNS names are stale; the link certificate when linkAt says. The caller
// holds the lock.
func (h *mtlsHook) nextIssue(now time.Time) time.Duration {
	wait := h.renewAt(h.cert).Sub(now)
	if h.namesStale() {
		wait = 0
	}
	if at, ok := h.linkAt(); ok {
		wait = min(wait, at.Sub(now))
	}
	return max(wait, 0)
}

// certDue returns whether the workload certificate is to be renewed at now:
// its renewal time has come or its DNS names are stale. The caller holds the
// lock.
func (h *mtlsHook) certDue(now time.Time) bool {
	return !now.Before(h.renewAt(h.cert)) || h.namesStale()
}

// linkAt returns when the renewal loop requests the link certificate, and
// false if the task gets none: at its renewal time, at once while the task
// has none, and never before the retry time of a failed request. The caller
// holds the lock.
func (h *mtlsHook) linkAt() (time.Time, bool) {
	if !h.wantsLink() {
		return time.Time{}, false
	}
	var at time.Time
	if h.link != nil {
		at = h.renewAt(h.link)
	}
	if h.linkRetryAt.After(at) {
		at = h.linkRetryAt
	}
	return at, true
}

// linkDue returns whether the link certificate is to be requested at now.
// The caller holds the lock.
func (h *mtlsHook) linkDue(now time.Time) bool {
	at, ok := h.linkAt()
	return ok && !now.Before(at)
}

// renewLink requests the link certificate once, for the renewal loop, and
// returns the changed files. A failure is retried after a backoff instead of
// in place, so the workload certificate keeps being renewed while, for
// example, the link CA of the region is not installed; the first failure of
// a series is reported with a task event. The caller holds the lock.
func (h *mtlsHook) renewLink(now time.Time) mtlsChange {
	added, err := h.issueLink()
	if err != nil {
		h.linkBackoff = min(max(2*h.linkBackoff, mtlsRetryMin), mtlsRetryMax)
		h.linkRetryAt = now.Add(h.linkBackoff)
		h.logger.Warn("failed to get the mTLS link certificate, retrying", "error", err, "retry_in", h.linkBackoff)
		if !h.linkFailing {
			h.linkFailing = true
			h.events.EmitEvent(structs.NewTaskEvent(structs.TaskHookFailed).
				SetDisplayMessage(fmt.Sprintf("Failed to get the mTLS link certificate: %s", mtlsErrorMessage(err))))
		}
		return 0
	}
	if h.linkFailing {
		h.logger.Info("got the mTLS link certificate after failures")
	}
	h.linkRetryAt, h.linkBackoff, h.linkFailing = time.Time{}, 0, false
	if added {
		return mtlsChangeCert | mtlsChangeBundle
	}
	return mtlsChangeCert
}

// watchRoots follows the trust bundle with blocking queries. It rewrites the
// bundle file on every change and signals when the active CA is no longer
// the one that signed the current certificate. Norca: the same query carries
// the link bundle of the region, which it writes to link-bundle.pem of a task
// that has a link certificate, so a new link root reaches a running task at
// once and not only at the renewal of its link certificate.
func (h *mtlsHook) watchRoots(ctx context.Context, rotated chan<- struct{}) {
	backoff := mtlsRetryMin
	for ctx.Err() == nil {
		h.lock.Lock()
		index := h.rootIdx
		h.lock.Unlock()

		roots, err := h.fetchRoots(ctx, index, true)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			h.logger.Debug("failed to fetch the mTLS trust bundle", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, mtlsRetryMax)
			continue
		}
		backoff = mtlsRetryMin
		if ctx.Err() != nil {
			return
		}

		h.lock.Lock()
		changed := roots.Index != h.rootIdx
		h.rootIdx = roots.Index
		var stale, added bool
		if changed {
			var err error
			if added, err = h.writeBundle(roots); err != nil {
				h.logger.Error("failed to write the mTLS trust bundle", "error", err)
			}
			linkAdded, err := h.writeLinkBundle(roots)
			if err != nil {
				h.logger.Error("failed to write the mTLS link bundle", "error", err)
			}
			added = added || linkAdded
			h.activeRoot = roots.ActiveRootID
			stale = h.cert != nil && roots.ActiveRootID != "" && roots.ActiveRootID != h.cert.rootID
			if stale {
				h.reissuing.Store(true)
			}
		}
		h.lock.Unlock()

		if added {
			h.changed(mtlsChangeBundle)
		}
		if stale {
			h.logger.Info("certificate authority rotated, re-issuing the mTLS certificate", "root_id", roots.ActiveRootID)
			select {
			case rotated <- struct{}{}:
			default:
			}
		}
	}
}

// fetchRoots reads the trust bundle; with blocking set, it waits for a
// change after index.
func (h *mtlsHook) fetchRoots(ctx context.Context, index uint64, blocking bool) (*structs.MTLSRootsResponse, error) {
	backoff := mtlsRetryMin
	for {
		args := &structs.MTLSRootsRequest{
			QueryOptions: structs.QueryOptions{
				Region:     h.region,
				AllowStale: true,
				AuthToken:  h.nodeKey,
			},
		}
		if blocking {
			args.MinQueryIndex = index
			args.MaxQueryTime = mtlsRootsWait
		}
		var reply structs.MTLSRootsResponse
		err := h.rpc.RPC("MTLS.Roots", args, &reply)
		if err == nil {
			if reply.ActiveRootID == "" {
				err = errors.New("the certificate authority of the region is not initialized yet")
			} else {
				return &reply, nil
			}
		}
		if blocking || mtlsPermanentError(err) {
			return nil, err
		}
		h.logger.Debug("waiting for the mTLS trust bundle", "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, mtlsRetryMax)
	}
}

// issueWithRetry gets a new workload certificate, retrying temporary
// failures until the context ends. The caller holds the lock.
func (h *mtlsHook) issueWithRetry(ctx context.Context) error {
	return h.retryLocked(ctx, "an mTLS certificate", h.issue)
}

// retryLocked runs issue until it succeeds, retrying temporary failures with
// a backoff until the context ends; a permanent failure fails the task. The
// first temporary failure is reported with a task event naming what, the
// certificate. The caller holds the lock, which is released while waiting.
func (h *mtlsHook) retryLocked(ctx context.Context, what string, issue func() error) error {
	backoff := mtlsRetryMin
	reported := false
	for {
		err := issue()
		if err == nil {
			return nil
		}
		if mtlsPermanentError(err) {
			return structs.NewRecoverableError(fmt.Errorf("failed to get %s: %w", what, err), false)
		}
		h.logger.Warn("failed to get an mTLS item, retrying", "item", what, "error", err)
		if !reported {
			reported = true
			h.events.EmitEvent(structs.NewTaskEvent(structs.TaskSetup).
				SetMessage(fmt.Sprintf("Waiting for %s: %s", what, mtlsErrorMessage(err))))
		}
		h.lock.Unlock()
		select {
		case <-ctx.Done():
			h.lock.Lock()
			return ctx.Err()
		case <-time.After(backoff):
		}
		h.lock.Lock()
		backoff = min(2*backoff, mtlsRetryMax)
	}
}

// mtlsPermanentError returns whether retrying a request can't help. A 409
// is not permanent: for a link certificate it means the servers already have
// an update that removed the group's link service and the hook hasn't, and
// the next attempt finds the update (prestartLink).
func mtlsPermanentError(err error) bool {
	if structs.IsErrPermissionDenied(err) {
		return true
	}
	if code, _, ok := structs.CodeFromRPCCodedErr(err); ok {
		return code == http.StatusBadRequest || code == http.StatusNotFound || code == http.StatusForbidden
	}
	return false
}

// mtlsErrorMessage returns the message of an error for a task event: the
// text of err with the coded RPC error it wraps, if any, reduced to its
// message without the code.
func mtlsErrorMessage(err error) string {
	full := err.Error()
	for e := err; e != nil; e = errors.Unwrap(e) {
		if _, msg, ok := structs.CodeFromRPCCodedErr(e); ok {
			return strings.Replace(full, e.Error(), msg, 1)
		}
	}
	return full
}

// sign generates a key pair and has the servers sign a certificate for it,
// the link certificate with link and else the workload certificate. It
// returns the reply and the key in PEM. The caller holds the lock.
func (h *mtlsHook) sign(link bool) (*structs.MTLSSignResponse, []byte, error) {
	token := h.alloc.SignedIdentities[h.taskName]
	if token == "" {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "the task has no workload identity")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return nil, nil, err
	}
	args := &structs.MTLSSignRequest{
		AllocID:       h.alloc.ID,
		TaskName:      h.taskName,
		IdentityToken: token,
		CSR:           string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})),
		Link:          link,
		WriteRequest: structs.WriteRequest{
			Region:    h.region,
			AuthToken: h.nodeKey,
		},
	}
	var reply structs.MTLSSignResponse
	if err := h.rpc.RPC("MTLS.SignCertificate", args, &reply); err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return &reply, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

// issue generates a key pair, has the servers sign a workload certificate
// for it and writes both. The caller holds the lock.
func (h *mtlsHook) issue() error {
	// The servers choose the names from the allocation in their state,
	// which an update reaches before it reaches the client.
	names := h.groupNames()
	reply, keyPEM, err := h.sign(false)
	if err != nil {
		return err
	}
	if err := h.writePair(mtlsCertSet, mtlsKeyFile, keyPEM, mtlsCertFile, []byte(reply.CertPEM)); err != nil {
		return err
	}
	h.cert = &mtlsIssued{
		rootID:    reply.RootID,
		spiffeID:  reply.SPIFFEID,
		notBefore: reply.NotBefore,
		notAfter:  reply.NotAfter,
		dnsNames:  names,
	}
	h.logger.Debug("issued mTLS certificate", "spiffe_id", reply.SPIFFEID, "not_after", reply.NotAfter,
		"renew_at", h.renewAt(h.cert).Format(time.RFC3339))
	return nil
}

// issueLink generates a key pair, has the servers sign a link certificate for
// it, and writes the link bundle, the key and the chain. It returns whether
// the link bundle got a root the previous file didn't have. The caller holds
// the lock.
func (h *mtlsHook) issueLink() (bool, error) {
	reply, keyPEM, err := h.sign(true)
	if err != nil {
		return false, err
	}
	// A server without link certificates ignores the request and signs a
	// workload certificate.
	if reply.ChainPEM == "" || reply.LinkBundlePEM == "" {
		return false, errors.New("the servers answered without a link certificate: all servers of the region must support region links")
	}
	// The bundle is a secret of its own for Envoy and is written first: the
	// root of the new chain is trusted before the chain is presented, and a
	// restored client that finds the new chain finds its root (loadLink).
	added, err := h.replaceBundle(mtlsLinkCAFile, []byte(strings.TrimSpace(reply.LinkBundlePEM)+"\n"))
	if err != nil {
		return false, err
	}
	if err := h.writePair(mtlsLinkSet, mtlsLinkKeyFile, keyPEM, mtlsLinkCertFile, []byte(reply.ChainPEM)); err != nil {
		return false, err
	}
	h.link = &mtlsIssued{
		spiffeID:  reply.SPIFFEID,
		notBefore: reply.NotBefore,
		notAfter:  reply.NotAfter,
	}
	h.logger.Debug("issued mTLS link certificate", "spiffe_id", reply.SPIFFEID, "not_after", reply.NotAfter,
		"renew_at", h.renewAt(h.link).Format(time.RFC3339))
	return added, nil
}

// writeBundle writes the trust bundle file when its contents changed, and
// returns whether the new bundle has a CA the previous file didn't have. The
// caller holds the lock.
func (h *mtlsHook) writeBundle(roots *structs.MTLSRootsResponse) (bool, error) {
	var b strings.Builder
	for _, root := range roots.Roots {
		if root == nil || root.RootCert == "" {
			continue
		}
		b.WriteString(strings.TrimSpace(root.RootCert))
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return false, errors.New("the trust bundle is empty")
	}
	return h.replaceBundle(mtlsCAFile, []byte(b.String()))
}

// writeLinkBundle writes the link bundle of roots to link-bundle.pem of a
// task that has a link certificate, when its contents changed, and returns
// whether it has a root the previous file didn't have. A task without a link
// certificate gets the file with its certificate; an empty link bundle (the
// region has no link root, or a server without it answered) leaves the file
// as it is. The caller holds the lock.
func (h *mtlsHook) writeLinkBundle(roots *structs.MTLSRootsResponse) (bool, error) {
	bundle := strings.TrimSpace(roots.LinkBundlePEM)
	if h.link == nil || bundle == "" {
		return false, nil
	}
	return h.replaceBundle(mtlsLinkCAFile, []byte(bundle+"\n"))
}

// replaceBundle writes the bundle file name when its contents changed, and
// returns whether the new bundle has a certificate the previous file didn't
// have. The caller holds the lock.
func (h *mtlsHook) replaceBundle(name string, bundle []byte) (bool, error) {
	old, _ := h.readFile(name)
	if bytes.Equal(old, bundle) {
		return false, nil
	}
	if err := h.writeFile(name, bundle); err != nil {
		return false, err
	}
	return mtlsBundleAdded(old, bundle), nil
}

// mtlsBundleAdded returns whether the PEM bundle next has a certificate prev
// doesn't have.
func mtlsBundleAdded(prev, next []byte) bool {
	have := make(map[string]struct{})
	for rest := prev; ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		have[string(block.Bytes)] = struct{}{}
	}
	for rest := next; ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			return false
		}
		if _, ok := have[string(block.Bytes)]; !ok {
			return true
		}
	}
}

// loadCert returns the certificate a task restored after a client restart
// uses: the files of the mtls directory, if the key matches the certificate
// and a CA of the trust bundle signed it. The caller holds the lock.
func (h *mtlsHook) loadCert(roots *structs.MTLSRootsResponse) *mtlsIssued {
	files, err := mtlsproxy.ReadFileSet(mtlsAllocDir(h.dir), h.dir, mtlsCertFile, mtlsKeyFile)
	if err != nil {
		return nil
	}
	pair, err := tls.X509KeyPair(files[0], files[1])
	if err != nil {
		return nil
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || len(leaf.URIs) != 1 || !time.Now().Before(leaf.NotAfter) {
		return nil
	}
	for _, root := range roots.Roots {
		if root == nil {
			continue
		}
		block, _ := pem.Decode([]byte(root.RootCert))
		if block == nil {
			continue
		}
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil || leaf.CheckSignatureFrom(ca) != nil {
			continue
		}
		// The names are those the certificate holds (sorted, as the
		// servers sign them): the restored allocation may already have
		// new ones, as the client saves an update before its hooks run
		// and the re-issue may not have finished before the restart.
		cert := &mtlsIssued{
			rootID:    root.ID,
			spiffeID:  leaf.URIs[0].String(),
			notBefore: leaf.NotBefore,
			notAfter:  leaf.NotAfter,
			dnsNames:  slices.Sorted(slices.Values(leaf.DNSNames)),
		}
		h.logger.Debug("using the existing mTLS certificate", "spiffe_id", cert.spiffeID, "not_after", cert.notAfter)
		return cert
	}
	return nil
}

// loadLink returns the link certificate a task restored after a client
// restart uses: the link files of the mtls directory, if the key matches the
// certificate, the certificate is valid and its chain leads to a root of the
// link bundle. The identity is the one the certificate holds. The caller
// holds the lock.
func (h *mtlsHook) loadLink() *mtlsIssued {
	files, err := mtlsproxy.ReadFileSet(mtlsAllocDir(h.dir), h.dir, mtlsLinkCertFile, mtlsLinkKeyFile)
	if err != nil {
		return nil
	}
	bundle, err := h.readFile(mtlsLinkCAFile)
	if err != nil {
		return nil
	}
	pair, err := tls.X509KeyPair(files[0], files[1])
	if err != nil {
		return nil
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || len(leaf.URIs) != 1 {
		return nil
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		return nil
	}
	for _, der := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil
		}
		intermediates.AddCert(cert)
	}
	// The validity of the whole chain and the name constraint of the
	// intermediate are checked too.
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		h.logger.Debug("not using the existing mTLS link certificate", "error", err)
		return nil
	}
	link := &mtlsIssued{
		spiffeID:  leaf.URIs[0].String(),
		notBefore: leaf.NotBefore,
		notAfter:  leaf.NotAfter,
	}
	h.logger.Debug("using the existing mTLS link certificate", "spiffe_id", link.spiffeID, "not_after", link.notAfter)
	return link
}

// changed records new files for the change mode.
func (h *mtlsHook) changed(c mtlsChange) {
	h.changeLock.Lock()
	h.pendingChanges |= c
	h.changeLock.Unlock()
	select {
	case h.changeCh <- struct{}{}:
	default:
	}
}

// applyChanges applies the change mode after new files were written, until
// the context ends. Changes during a short delay with a random splay are
// coalesced; after a CA rotation, it also waits for the re-issued
// certificate, so the new CA in the bundle and the new certificate lead to a
// single restart or signal.
func (h *mtlsHook) applyChanges(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.changeCh:
		}

		deadline := time.Now().Add(mtlsChangeMaxWait)
		delay := h.changeCoalesce
		if h.changeSplay > 0 {
			delay += time.Duration(mrand.Int63n(int64(h.changeSplay)))
		}
		timer := time.NewTimer(delay)
	wait:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				if h.reissuing.Load() && time.Now().Before(deadline) {
					timer.Reset(mtlsChangePoll)
					continue
				}
				break wait
			}
		}

		// Changes recorded until now are applied by this round.
		select {
		case <-h.changeCh:
		default:
		}
		h.changeLock.Lock()
		changes := h.pendingChanges
		h.pendingChanges = 0
		onCert, onBundle := h.onCert, h.onBundle
		h.changeLock.Unlock()
		h.apply(ctx, changes, onCert, onBundle)
	}
}

// apply restarts or signals the running task for changed files.
func (h *mtlsHook) apply(ctx context.Context, changes mtlsChange, onCert, onBundle structs.MTLSChangeAction) {
	var action structs.MTLSChangeAction
	if changes&mtlsChangeCert != 0 {
		action = action.Merge(onCert)
	}
	if changes&mtlsChangeBundle != 0 {
		action = action.Merge(onBundle)
	}
	if action.IsNoop() || h.lifecycle == nil {
		return
	}
	// A task that isn't running reads the current files when it starts.
	if !h.lifecycle.IsRunning() {
		return
	}

	msg := changes.String()
	if action.Restart {
		h.logger.Info("restarting the task", "reason", msg)
		err := h.lifecycle.Restart(ctx, structs.NewTaskEvent(structs.TaskRestartSignal).SetDisplayMessage(msg), false)
		if err != nil && !errors.Is(err, ErrTaskNotRunning) && ctx.Err() == nil {
			h.logger.Error("failed to restart the task", "reason", msg, "error", err)
		}
		return
	}
	for _, name := range action.Signals {
		sig, err := signals.Parse(name)
		if err != nil {
			h.events.EmitEvent(structs.NewTaskEvent(structs.TaskHookFailed).
				SetDisplayMessage(fmt.Sprintf("mtls: invalid change_signal %q", name)))
			continue
		}
		h.logger.Debug("signaling the task", "signal", name, "reason", msg)
		event := structs.NewTaskEvent(structs.TaskSignaling).SetTaskSignal(sig).SetDisplayMessage(msg)
		err = h.lifecycle.Signal(event, name)
		if err == nil || errors.Is(err, ErrTaskNotRunning) {
			continue
		}
		// Like templates: a task that can't be told about its new
		// certificate is killed, and its restart policy applies.
		_ = h.lifecycle.Kill(ctx, structs.NewTaskEvent(structs.TaskKilling).SetFailsTask().
			SetDisplayMessage(fmt.Sprintf("mtls: failed to send signal %s: %v", name, err)))
		return
	}
}

// mtlsAllocDir returns the directory of the allocation for its mtls directory
// <task>/secrets/mtls: the task can change what is below it (taskfs).
func mtlsAllocDir(dir string) string {
	return taskfs.AllocDirOf(filepath.Dir(dir))
}

// readFile reads a single file of the mtls directory. The caller holds the lock.
func (h *mtlsHook) readFile(name string) ([]byte, error) {
	return taskfs.ReadFile(mtlsAllocDir(h.dir), filepath.Join(h.dir, name))
}

// writeFile atomically replaces a single file of the mtls directory, owned
// by the task user like the workload identity token. The caller holds the
// lock.
func (h *mtlsHook) writeFile(name string, contents []byte) error {
	return h.fileWriter().WriteFile(name, h.user(), contents)
}

// writePair replaces a certificate and its key of the mtls directory, owned
// by the task user, with one move: the key file and the certificate file
// are links into the current version of the set (mtlsproxy.FileSetWriter).
// Where symlinks are not available, the key is written first, so a reader
// that sees the new certificate finds its key. The caller holds the lock.
func (h *mtlsHook) writePair(set, keyName string, keyPEM []byte, certName string, certPEM []byte) error {
	return h.fileWriter().Write(set, h.user(), []mtlsproxy.File{
		{Name: keyName, Contents: keyPEM},
		{Name: certName, Contents: certPEM},
	})
}

// fileWriter returns the writer of the files of the mtls directory. The
// caller holds the lock.
func (h *mtlsHook) fileWriter() *mtlsproxy.FileSetWriter {
	if h.files == nil || h.files.Dir != h.dir {
		h.files = &mtlsproxy.FileSetWriter{Dir: h.dir, AllocDir: mtlsAllocDir(h.dir), Logger: h.logger}
	}
	return h.files
}

// user is the user the task runs as, the owner of the written files.
func (h *mtlsHook) user() string {
	if h.taskUser == nil {
		return ""
	}
	return h.taskUser()
}
