// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"
)

// Native mTLS certificate authority.
//
// Every region has its own CA, managed by the leader of the region. The CA
// certificate is public and lives in Raft (table mtls_roots); the private key
// is stored next to it, encrypted with the active root key of the keyring,
// exactly like Variables. It is therefore replicated to every server by Raft,
// included in every snapshot and backup, and can only be decrypted by servers
// that hold the keyring, which a full restore brings back first. When the root
// key rotates, the leader re-encrypts the CA key with the new one, and the
// keyring garbage collector never deletes a root key that still encrypts a CA
// key.
//
// Workload mTLS is region-local: the trust bundle of a region holds only the
// CAs of the region, so a workload certificate is trusted in the region that
// issued it and nowhere else.

var (
	// mtlsCAInterval is the period of the leader's CA maintenance. Tests
	// lower it.
	mtlsCAInterval = time.Minute

	// mtlsCARetryInterval is the period of the CA maintenance while it
	// fails, for example until the keyring is initialized.
	mtlsCARetryInterval = 2 * time.Second

	// mtlsRetiredRootGrace is how long a retired CA stays in the trust bundle
	// after the last certificate it could have signed has expired.
	mtlsRetiredRootGrace = time.Hour
)

// mtlsCA holds the state of the certificate authority on a server.
type mtlsCA struct {
	srv    *Server
	logger hclog.Logger

	// lock serializes changes of the CA (leader loop and rotation RPC).
	lock sync.Mutex

	// linkLock serializes changes of the link CA (request, install and the
	// maintenance of the leader loop) and guards linkWarnedAt and
	// linkFailWarnedAt.
	linkLock sync.Mutex

	// linkWarnedAt is when this leader last warned about the link CA (its
	// expiry, or an intermediate of another trust domain), linkFailWarnedAt
	// when it last warned that the maintenance of the link CA failed; each
	// is zero until its first warning after gaining the leadership.
	// linkWarnInterval is the least time between two warnings of one kind,
	// linkCAWarningInterval if zero.
	linkWarnedAt     time.Time
	linkFailWarnedAt time.Time
	linkWarnInterval time.Duration

	signersLock sync.Mutex
	signers     map[string]*mtlsSigner
}

// mtlsSigner is the decrypted key of a CA.
type mtlsSigner struct {
	cert *x509.Certificate
	key  crypto.Signer

	// keyID and ciphertext identify the encrypted form the signer was
	// decrypted from, so a re-encrypted root is decrypted again.
	keyID      string
	ciphertext []byte
}

func newMTLSCA(srv *Server, logger hclog.Logger) *mtlsCA {
	return &mtlsCA{
		srv:     srv,
		logger:  logger.Named("mtls"),
		signers: make(map[string]*mtlsSigner),
	}
}

// mtlsConfig returns the finalized mtls configuration of the server, with the
// trust domain default applied.
func (s *Server) mtlsConfig() *config.MTLSConfig {
	conf := s.config.MTLSConfig.Copy()
	if conf == nil {
		conf = &config.MTLSConfig{}
	}
	if err := conf.Finalize(); err != nil {
		// The agent validates the configuration; fall back to the defaults
		// for configurations built in code.
		s.logger.Named("mtls").Warn("invalid mtls configuration, using defaults", "error", err)
		td := conf.TrustDomain
		conf = config.DefaultMTLSConfig()
		conf.TrustDomain = td
	}
	if conf.TrustDomain == "" {
		conf.TrustDomain = defaultMTLSTrustDomain(s.config.Region)
	}
	return conf
}

// defaultMTLSTrustDomain derives the default trust domain from a region name.
func defaultMTLSTrustDomain(region string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(region) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		b.WriteString("global")
	}
	b.WriteString(".norca")
	return b.String()
}

// mtlsSplitRoots splits the roots of the state into the active root of the
// region, its prepared root (structs.MTLSRoot.IsPrepared), the other roots of
// the region and the roots of other regions; the leader deletes the last
// ones. Of several prepared roots, the one that the state had first is
// returned and the others are in local: their times come from clocks, which can
// give two the same time or the later one the earlier time.
func mtlsSplitRoots(region string, roots []*structs.MTLSRoot) (active, prepared *structs.MTLSRoot, local, foreign []*structs.MTLSRoot) {
	for _, root := range roots {
		switch {
		case root.Region != region:
			foreign = append(foreign, root)
		case root.Active && active == nil:
			active = root
		case root.IsPrepared() && prepared == nil:
			prepared = root
		case root.IsPrepared() && root.CreateIndex < prepared.CreateIndex:
			local = append(local, prepared)
			prepared = root
		default:
			local = append(local, root)
		}
	}
	return active, prepared, local, foreign
}

// mtlsActiveRoot returns the active root of the region among roots, or nil.
func mtlsActiveRoot(region string, roots []*structs.MTLSRoot) *structs.MTLSRoot {
	active, _, _, _ := mtlsSplitRoots(region, roots) //nolint:dogsled // only the active root is wanted
	return active
}

// generateMTLSRoot creates a new CA for the region: an ECDSA P-256 key and a
// self-signed CA certificate carrying the SPIFFE ID of the trust domain. The
// private key is encrypted with the active root key of the keyring.
func (s *Server) generateMTLSRoot(trustDomain string, ttl time.Duration) (*structs.MTLSRoot, *mtlsSigner, error) {
	if err := structs.ValidateSPIFFETrustDomain(trustDomain); err != nil {
		return nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate CA key: %w", err)
	}
	id := uuid.Generate()
	now := time.Now().UTC().Truncate(time.Second)
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	skid, err := subjectKeyID(key.Public())
	if err != nil {
		return nil, nil, err
	}
	tdURI := &url.URL{Scheme: "spiffe", Host: trustDomain}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   fmt.Sprintf("Norca mTLS CA %s %s", s.config.Region, id[:8]),
			Organization: []string{"Norca"},
		},
		URIs:                  []*url.URL{tdURI},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(ttl),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		SubjectKeyId:          skid,
		AuthorityKeyId:        skid,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create CA certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	ciphertext, keyID, err := s.encrypter.Encrypt(keyDER)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to encrypt CA key: %w", err)
	}
	root := &structs.MTLSRoot{
		ID:           id,
		Region:       s.config.Region,
		TrustDomain:  trustDomain,
		RootCert:     string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		SigningKey:   ciphertext,
		SigningKeyID: keyID,
		Active:       true,
		NotBefore:    cert.NotBefore,
		NotAfter:     cert.NotAfter,
	}
	return root, &mtlsSigner{cert: cert, key: key, keyID: keyID, ciphertext: ciphertext}, nil
}

// generatePreparedMTLSRoot creates the next CA of the region, prepared at
// now: it is not active, so it signs nothing until it is activated.
func (s *Server) generatePreparedMTLSRoot(trustDomain string, ttl time.Duration, now time.Time) (*structs.MTLSRoot, error) {
	root, _, err := s.generateMTLSRoot(trustDomain, ttl)
	if err != nil {
		return nil, err
	}
	root.Active = false
	root.PreparedAt = now
	return root, nil
}

func randomSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("failed to generate serial number: %w", err)
	}
	return serial, nil
}

// subjectKeyID computes a key identifier: the SHA-1 hash of the encoded
// public key (RFC 5280 allows any method that yields unique values).
func subjectKeyID(pub crypto.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum(der)
	return sum[:], nil
}

// parseMTLSRootCert decodes the certificate of a root.
func parseMTLSRootCert(root *structs.MTLSRoot) (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(root.RootCert))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("root %s has no PEM certificate", root.ID)
	}
	return x509.ParseCertificate(block.Bytes)
}

// signer returns the decrypted key of a root of the region.
func (m *mtlsCA) signer(root *structs.MTLSRoot) (*mtlsSigner, error) {
	m.signersLock.Lock()
	defer m.signersLock.Unlock()

	if cached, ok := m.signers[root.ID]; ok && cached.keyID == root.SigningKeyID && bytes.Equal(cached.ciphertext, root.SigningKey) {
		return cached, nil
	}
	if len(root.SigningKey) == 0 {
		return nil, fmt.Errorf("CA %s has no signing key", root.ID)
	}
	keyDER, err := m.srv.encrypter.Decrypt(root.SigningKey, root.SigningKeyID)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt the key of CA %s with root key %s: %w", root.ID, root.SigningKeyID, err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(keyDER)
	if err != nil {
		return nil, fmt.Errorf("invalid key of CA %s: %w", root.ID, err)
	}
	key, ok := parsed.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("invalid key type of CA %s", root.ID)
	}
	cert, err := parseMTLSRootCert(root)
	if err != nil {
		return nil, err
	}
	signer := &mtlsSigner{cert: cert, key: key, keyID: root.SigningKeyID, ciphertext: slices.Clone(root.SigningKey)}
	m.signers[root.ID] = signer
	return signer, nil
}

// forgetSigners drops the cached keys of the roots other than keep: the
// roots that are no longer active or prepared.
func (m *mtlsCA) forgetSigners(keep ...string) {
	m.signersLock.Lock()
	defer m.signersLock.Unlock()
	for id := range m.signers {
		if !slices.Contains(keep, id) {
			delete(m.signers, id)
		}
	}
}

// parseWorkloadCSR decodes and checks a PEM certificate signing request.
func parseWorkloadCSR(csrPEM string) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode([]byte(csrPEM))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("CSR must be a PEM encoded CERTIFICATE REQUEST")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("invalid CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("invalid CSR signature: %w", err)
	}
	switch pub := csr.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if pub.Curve != elliptic.P256() && pub.Curve != elliptic.P384() {
			return nil, errors.New("CSR key must use the P-256 or P-384 curve")
		}
	case ed25519.PublicKey:
	case *rsa.PublicKey:
		if pub.N.BitLen() < 2048 {
			return nil, errors.New("CSR RSA key must have at least 2048 bits")
		}
	default:
		return nil, errors.New("unsupported CSR key type")
	}
	return csr, nil
}

// signWorkloadCert issues a workload certificate for the public key of the
// CSR. The identity comes from the arguments, never from the CSR.
func signWorkloadCert(signer *mtlsSigner, csr *x509.CertificateRequest, spiffeID string, dnsNames []string, ttl time.Duration) (string, *x509.Certificate, error) {
	uri, err := url.Parse(spiffeID)
	if err != nil {
		return "", nil, fmt.Errorf("invalid SPIFFE ID: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return "", nil, err
	}
	skid, err := subjectKeyID(csr.PublicKey)
	if err != nil {
		return "", nil, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	notAfter := now.Add(ttl)
	if notAfter.After(signer.cert.NotAfter) {
		notAfter = signer.cert.NotAfter
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		URIs:                  []*url.URL{uri},
		DNSNames:              dnsNames,
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageKeyAgreement,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		SubjectKeyId:          skid,
		AuthorityKeyId:        signer.cert.SubjectKeyId,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, signer.cert, csr.PublicKey, signer.key)
	if err != nil {
		return "", nil, fmt.Errorf("failed to sign certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return "", nil, err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), cert, nil
}

// signLinkCert issues a link certificate with the link intermediate of the
// region for the public key of the CSR: the SPIFFE ID and no other name, as
// the intermediate's name constraint permits URI names only. Like a workload
// certificate, it is valid for ttl and never past the intermediate.
func signLinkCert(signer *mtlsSigner, csr *x509.CertificateRequest, spiffeID string, ttl time.Duration) (string, *x509.Certificate, error) {
	return signWorkloadCert(signer, csr, spiffeID, nil, ttl)
}

// runMTLSCA is the leader loop of the certificate authority: it creates the
// CA of the region, rotates it when needed, re-encrypts its key after a root
// key rotation and removes the roots that are no longer trusted.
func (s *Server) runMTLSCA(stopCh <-chan struct{}) {
	conf := s.mtlsConfig()
	if !conf.IsEnabled() {
		return
	}
	// A former leader shows no prepared CA: the gauge of the region is the
	// leader's.
	defer setMTLSPreparedGauge(false)
	// The same for the time left of the link CA, and a new leader warns
	// about the link CA at its first pass.
	defer resetMTLSLinkCAGauge()
	s.mtls.resetLinkCAWarning()
	if limit, ok := mtlsActivationDelayCut(conf); ok {
		s.mtls.logger.Warn("ca_activation_delay is longer than the time left of the CA after the preparation of the next one: the next CA is activated earlier, once less than leaf_cert_ttl is left of the active one",
			"ca_activation_delay", conf.ActivationDelay(), "longest_delay", limit,
			"ca_cert_ttl", conf.CACertTTL, "leaf_cert_ttl", conf.LeafCertTTL)
	}
	// Norca: the workload CA and the link CA are scheduled apart, so a
	// lasting failure of one does not put the other into the retry.
	var sched mtlsCASchedule
	workload := func() error {
		err := panics.Pass(s.mtls.logger, "mtls_ca", s.mtls.reconcile)
		if err != nil {
			if errors.Is(err, errMTLSNotReady) {
				s.mtls.logger.Debug("certificate authority not ready", "error", err)
			} else {
				s.mtls.logger.Warn("certificate authority maintenance failed", "error", err)
			}
		}
		return err
	}
	// The link CA of region links: the gauge and the warning of its
	// expiry, and its keys after a rotation of the root key.
	link := func() error {
		err := panics.Pass(s.mtls.logger, "mtls_link_ca", func() error { return s.mtls.maintainLinkCA(time.Now()) })
		if err != nil {
			s.mtls.logLinkMaintenanceError(err, time.Now())
		}
		return err
	}
	// Norca: a change of the keyring (a rotation of the root key) wakes
	// the loop at once, so the key of the CA is encrypted with the new
	// active root key right away: until then the old root key can't be
	// removed (Keyring.Delete answers 409). The timer stays for the
	// rest of the maintenance.
	watchKeyring := func() (<-chan error, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		ws := memdb.NewWatchSet()
		_, _ = s.State().GetActiveRootKeyMeta(ws)
		return ws.WatchCh(ctx), cancel
	}
	keyringChanged, cancelWatch := watchKeyring()
	defer func() { cancelWatch() }()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-timer.C:
		case <-keyringChanged:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			// Both CAs encrypt their keys with the active root key.
			sched.wake()
		}
		// The next watch starts before the pass reads the keyring: a root key
		// that is rotated during the pass wakes the loop again.
		cancelWatch()
		keyringChanged, cancelWatch = watchKeyring()
		interval := mtlsCAInterval
		if s.config.mtlsCAInterval > 0 {
			interval = s.config.mtlsCAInterval
		}
		if !s.IsLeader() {
			timer.Reset(interval)
			continue
		}
		timer.Reset(sched.pass(time.Now(), interval, workload, link))
	}
}

// mtlsCASchedule (Norca) schedules the two parts of a pass of the CA loop:
// the workload CA (reconcile) and the link CA (maintainLinkCA). Each part
// runs when it is due: after a success one interval later; after a failure
// the workload CA retries every mtlsCARetryInterval (until the keyring is
// initialized, for example), and the link CA from mtlsCARetryInterval on,
// doubling up to the interval, since a failure of the link CA can last (a
// key of the link CA that can't be decrypted until an operator acts). A
// failure of one part never moves the other. The zero value runs both
// parts at the first pass.
type mtlsCASchedule struct {
	workloadDue, linkDue time.Time

	// linkRetry is the wait after the last failure of the link CA; 0 after
	// a success.
	linkRetry time.Duration
}

// wake makes both parts due at the next pass, as after a change of the
// keyring, and restarts the backoff of the link CA: the change may be what
// it waited for.
func (sc *mtlsCASchedule) wake() {
	sc.workloadDue = time.Time{}
	sc.linkDue = time.Time{}
	sc.linkRetry = 0
}

// pass runs the parts that are due at now and returns the wait until the
// next part is due.
func (sc *mtlsCASchedule) pass(now time.Time, interval time.Duration, workload, link func() error) time.Duration {
	if !now.Before(sc.workloadDue) {
		next := interval
		if workload() != nil {
			next = min(interval, mtlsCARetryInterval)
		}
		sc.workloadDue = now.Add(next)
	}
	if !now.Before(sc.linkDue) {
		if link() != nil {
			sc.linkRetry = min(interval, max(mtlsCARetryInterval, 2*sc.linkRetry))
			sc.linkDue = now.Add(sc.linkRetry)
		} else {
			sc.linkRetry = 0
			sc.linkDue = now.Add(interval)
		}
	}
	next := sc.workloadDue
	if sc.linkDue.Before(next) {
		next = sc.linkDue
	}
	return max(0, next.Sub(now))
}

// errMTLSNotReady is returned while the CA can't be managed yet.
var errMTLSNotReady = errors.New("native mTLS is not ready")

// ready returns an error wrapping errMTLSNotReady if the CA can't be managed
// yet.
func (m *mtlsCA) ready() error {
	if !ServersMeetMinimumNorcaVersion(m.srv.serf.Members(), m.srv.Region(), false) {
		return fmt.Errorf("%w: all servers must be running Norca %v or later", errMTLSNotReady, minNorcaFeaturesVersion)
	}
	keyMeta, err := m.srv.State().GetActiveRootKeyMeta(nil)
	if err != nil {
		return err
	}
	if keyMeta == nil {
		return fmt.Errorf("%w: the keyring has not been initialized yet", errMTLSNotReady)
	}
	if _, err := m.srv.encrypter.GetKey(keyMeta.KeyID); err != nil {
		return fmt.Errorf("%w: the active root key is not available yet: %v", errMTLSNotReady, err)
	}
	return nil
}

// reconcile brings the CA of the region to the wanted state. At two thirds
// of the life of the active CA it prepares the next one, which enters the
// trust bundle and signs nothing, and activates it ca_activation_delay later;
// with a delay of zero it creates and activates the next CA in one step, as a
// change of the trust domain always does, and so does a pass that finds
// nothing prepared and less than leaf_cert_ttl left of the active CA.
func (m *mtlsCA) reconcile() error {
	m.lock.Lock()
	defer m.lock.Unlock()

	if err := m.ready(); err != nil {
		return err
	}
	conf := m.srv.mtlsConfig()
	roots, err := m.srv.State().MTLSRoots(nil)
	if err != nil {
		return err
	}
	active, prepared, local, foreign := mtlsSplitRoots(m.srv.Region(), roots)
	now := time.Now().UTC()

	req := &structs.MTLSRootsUpsertRequest{}
	// A prepared root of another trust domain is never activated: a change
	// of the trust domain is one step.
	if prepared != nil && prepared.TrustDomain != conf.TrustDomain {
		req.DeleteIDs = append(req.DeleteIDs, prepared.ID)
		m.logger.Info("dropped the prepared certificate authority of another trust domain",
			"root_id", prepared.ID, "trust_domain", prepared.TrustDomain)
		prepared = nil
	}

	// next is the root that becomes active in this pass, if any.
	var next *structs.MTLSRoot
	switch {
	case active == nil && prepared != nil:
		next = activateMTLSRoot(prepared)
		prepared = nil
		m.logger.Info("activated the prepared certificate authority of the region", "root_id", next.ID, "trust_domain", next.TrustDomain)

	case active == nil:
		if next, _, err = m.srv.generateMTLSRoot(conf.TrustDomain, conf.CACertTTL); err != nil {
			return err
		}
		m.logger.Info("created the certificate authority of the region", "root_id", next.ID, "trust_domain", next.TrustDomain)

	case active.TrustDomain != conf.TrustDomain:
		if next, err = m.nextRoot(conf, prepared); err != nil {
			return err
		}
		prepared = nil
		m.logger.Info("rotated the certificate authority of the region for a new trust domain",
			"root_id", next.ID, "previous_root_id", active.ID, "trust_domain", next.TrustDomain)

	case mtlsRootNeedsRotation(active, now):
		delay := conf.ActivationDelay()
		pastDeadline := mtlsActivationDeadlinePassed(active, conf.LeafCertTTL, now)
		switch {
		case prepared == nil && delay > 0 && !pastDeadline:
			if prepared, err = m.srv.generatePreparedMTLSRoot(conf.TrustDomain, conf.CACertTTL, now); err != nil {
				return err
			}
			req.Roots = append(req.Roots, prepared)
			m.logger.Info("prepared the next certificate authority of the region", "root_id", prepared.ID,
				"active_root_id", active.ID, "activate_after", prepared.PreparedAt.Add(delay).Format(time.RFC3339))
			if err := m.rewrapInto(req, active); err != nil {
				return err
			}

		case prepared == nil || mtlsActivationDue(active, prepared, delay, conf.LeafCertTTL, now):
			switch {
			case prepared != nil && mtlsActivationEarly(prepared, delay, now):
				m.logger.Warn("activating the prepared certificate authority before ca_activation_delay has passed: less than leaf_cert_ttl is left of the active one",
					"root_id", prepared.ID, "previous_root_id", active.ID,
					"activate_after", prepared.PreparedAt.Add(delay).Format(time.RFC3339),
					"ca_not_after", active.NotAfter.Format(time.RFC3339))
			case prepared == nil && delay > 0:
				// Too late to prepare and wait: the next CA is created and
				// activated in one step.
				m.logger.Warn("rotating the certificate authority in one step without ca_activation_delay: less than leaf_cert_ttl is left of the active one",
					"previous_root_id", active.ID, "ca_activation_delay", delay,
					"ca_not_after", active.NotAfter.Format(time.RFC3339))
			}
			if next, err = m.nextRoot(conf, prepared); err != nil {
				return err
			}
			prepared = nil
			m.logger.Info("rotated the certificate authority of the region",
				"root_id", next.ID, "previous_root_id", active.ID, "trust_domain", next.TrustDomain)

		default:
			if err := m.rewrapInto(req, active, prepared); err != nil {
				return err
			}
		}

	default:
		if err := m.rewrapInto(req, active, prepared); err != nil {
			return err
		}
	}
	if next != nil {
		req.Roots = append(req.Roots, next)
		if active != nil {
			req.Roots = append(req.Roots, retireMTLSRoot(active, now))
		}
	}

	// Remove retired roots once no certificate they signed can be valid,
	// and every root of another region: a region trusts only its own CAs. A
	// retired root that still has a key (an older server retired it) loses
	// it. A second prepared root never signed anything and goes at once.
	for _, root := range local {
		switch {
		case root.IsPrepared(),
			!now.Before(root.NotAfter),
			!root.RotatedOutAt.IsZero() && now.After(root.RotatedOutAt.Add(conf.LeafCertTTL+mtlsRetiredRootGrace)):
			req.DeleteIDs = append(req.DeleteIDs, root.ID)
		case len(root.SigningKey) > 0 || root.RotatedOutAt.IsZero():
			req.Roots = append(req.Roots, retireMTLSRoot(root, now))
		}
	}
	for _, root := range foreign {
		req.DeleteIDs = append(req.DeleteIDs, root.ID)
	}

	if len(req.Roots) > 0 || len(req.DeleteIDs) > 0 {
		if _, _, err := m.srv.raftApply(structs.MTLSRootsUpsertRequestType|structs.IgnoreUnknownTypeFlag, req); err != nil {
			return err
		}
		if next != nil {
			active = next
		}
		m.forgetSigners(mtlsRootIDs(active, prepared)...)
	}
	setMTLSPreparedGauge(prepared != nil)
	return nil
}

// nextRoot returns the root that replaces the active one in one step: the
// prepared root, activated, or a new one. The prepared root, if any, is of
// the configured trust domain.
func (m *mtlsCA) nextRoot(conf *config.MTLSConfig, prepared *structs.MTLSRoot) (*structs.MTLSRoot, error) {
	if prepared != nil {
		// Norca: a prepared root whose key can't be decrypted would sign
		// nothing once active; the active root keeps signing instead.
		if _, err := m.signer(prepared); err != nil {
			return nil, mtlsKeyLostHint(err)
		}
		return activateMTLSRoot(prepared), nil
	}
	root, _, err := m.srv.generateMTLSRoot(conf.TrustDomain, conf.CACertTTL)
	return root, err
}

// rewrapInto adds to req the roots whose key has to be encrypted with the
// active root key of the keyring.
func (m *mtlsCA) rewrapInto(req *structs.MTLSRootsUpsertRequest, roots ...*structs.MTLSRoot) error {
	for _, root := range roots {
		if root == nil {
			continue
		}
		rewrapped, err := m.rewrap(root)
		if err != nil {
			return err
		}
		if rewrapped != nil {
			req.Roots = append(req.Roots, rewrapped)
			m.logger.Info("re-encrypted the key of the certificate authority with the active root key", "root_id", root.ID, "key_id", rewrapped.SigningKeyID)
		}
	}
	return nil
}

// mtlsRootIDs returns the IDs of the roots that are not nil.
func mtlsRootIDs(roots ...*structs.MTLSRoot) []string {
	var ids []string
	for _, root := range roots {
		if root != nil {
			ids = append(ids, root.ID)
		}
	}
	return ids
}

// setMTLSPreparedGauge sets the gauge that shows whether the region has a
// prepared CA, one that is in the trust bundle and not active yet.
func setMTLSPreparedGauge(prepared bool) {
	var v float32
	if prepared {
		v = 1
	}
	metrics.SetGauge([]string{"server", "mtls", "ca", "prepared"}, v)
}

// mtlsActivationDue reports whether the automatic rotation activates the
// prepared root: ca_activation_delay after its preparation, or earlier once
// less than the lifetime of a workload certificate is left of the active
// root, so the region never runs on an expired CA.
func mtlsActivationDue(active, prepared *structs.MTLSRoot, delay, leafTTL time.Duration, now time.Time) bool {
	return !now.Before(prepared.PreparedAt.Add(delay)) || mtlsActivationDeadlinePassed(active, leafTTL, now)
}

// mtlsActivationDeadlinePassed reports whether less than the lifetime of a
// workload certificate is left of the active root, or it has expired: the
// next root has to sign now, whatever ca_activation_delay says.
func mtlsActivationDeadlinePassed(active *structs.MTLSRoot, leafTTL time.Duration, now time.Time) bool {
	return !now.Before(active.NotAfter.Add(-leafTTL))
}

// mtlsActivationEarly reports whether an activation of the prepared root
// now comes before ca_activation_delay has passed: the deadline of
// mtlsActivationDue cut the delay short.
func mtlsActivationEarly(prepared *structs.MTLSRoot, delay time.Duration, now time.Time) bool {
	return now.Before(prepared.PreparedAt.Add(delay))
}

// mtlsActivationDelayCut returns the longest ca_activation_delay the
// automatic rotation can wait for, and whether the configured delay is
// longer: the next CA is prepared with a third of the life of the active one
// left, and activated once less than leaf_cert_ttl is left of it.
func mtlsActivationDelayCut(conf *config.MTLSConfig) (time.Duration, bool) {
	limit := conf.CACertTTL/3 - conf.LeafCertTTL
	return limit, conf.ActivationDelay() > limit
}

// mtlsRootNeedsRotation returns whether two thirds of the lifetime of the CA
// certificate have passed.
func mtlsRootNeedsRotation(root *structs.MTLSRoot, now time.Time) bool {
	lifetime := root.NotAfter.Sub(root.NotBefore)
	return now.After(root.NotBefore.Add(lifetime * 2 / 3))
}

// activateMTLSRoot returns a copy of a prepared root that signs: it keeps
// PreparedAt.
func activateMTLSRoot(prepared *structs.MTLSRoot) *structs.MTLSRoot {
	activated := prepared.Copy()
	activated.Active = true
	return activated
}

// retireMTLSRoot returns a copy of a root that no longer signs: it keeps its
// certificate in the trust bundle but loses its key.
func retireMTLSRoot(root *structs.MTLSRoot, now time.Time) *structs.MTLSRoot {
	retired := root.Copy()
	retired.Active = false
	retired.SigningKey = nil
	retired.SigningKeyID = ""
	if retired.RotatedOutAt.IsZero() {
		retired.RotatedOutAt = now
	}
	return retired
}

// rewrap re-encrypts the key of the active root with the active root key of
// the keyring, if it is encrypted with an older one. It returns nil if
// nothing has to change.
func (m *mtlsCA) rewrap(active *structs.MTLSRoot) (*structs.MTLSRoot, error) {
	keyMeta, err := m.srv.State().GetActiveRootKeyMeta(nil)
	if err != nil || keyMeta == nil || keyMeta.KeyID == active.SigningKeyID {
		return nil, err
	}
	signer, err := m.signer(active)
	if err != nil {
		return nil, mtlsKeyLostHint(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(signer.key)
	if err != nil {
		return nil, err
	}
	ciphertext, keyID, err := m.srv.encrypter.Encrypt(keyDER)
	if err != nil {
		return nil, err
	}
	if keyID == active.SigningKeyID {
		return nil, nil
	}
	rewrapped := active.Copy()
	rewrapped.SigningKey = ciphertext
	rewrapped.SigningKeyID = keyID
	return rewrapped, nil
}

// mtlsKeyLostHint adds to an error decrypting the key of a CA of the region
// what replaces the CA if the root key that encrypted it is lost (Norca),
// unless the server is only sealed.
func mtlsKeyLostHint(err error) error {
	if errors.Is(err, structs.ErrSealed) {
		return err
	}
	return fmt.Errorf("%w: if the root key is lost, rotate the certificate authority (norca mtls ca rotate): "+
		"it creates a new one without the lost key, and the clients re-issue their workload certificates", err)
}

// rotate replaces the active CA of the region: it activates the prepared CA,
// or a new one if none is prepared (prepare and activate in one step). The
// retired CA stays in the trust bundle until the certificates it signed have
// expired, and the clients re-issue their certificates with the new CA.
func (m *mtlsCA) rotate() (*structs.MTLSRoot, uint64, error) {
	m.lock.Lock()
	defer m.lock.Unlock()

	if err := m.ready(); err != nil {
		return nil, 0, err
	}
	conf := m.srv.mtlsConfig()
	roots, err := m.srv.State().MTLSRoots(nil)
	if err != nil {
		return nil, 0, err
	}
	active, prepared, _, _ := mtlsSplitRoots(m.srv.Region(), roots)
	req := &structs.MTLSRootsUpsertRequest{}
	if prepared != nil && prepared.TrustDomain != conf.TrustDomain {
		req.DeleteIDs = append(req.DeleteIDs, prepared.ID)
		prepared = nil
	}
	// Norca: a prepared root whose key can't be decrypted (its root key
	// was lost in a restore) is dropped, and a new CA is created and
	// activated in its place: rotate is the recovery of a CA whose key is
	// lost, and it never needs the key of the active root either.
	if prepared != nil {
		if _, err := m.signer(prepared); err != nil {
			if errors.Is(err, structs.ErrSealed) {
				return nil, 0, err
			}
			m.logger.Warn("rotate drops the prepared certificate authority whose key can't be decrypted",
				"root_id", prepared.ID, "key_id", prepared.SigningKeyID, "error", err)
			req.DeleteIDs = append(req.DeleteIDs, prepared.ID)
			prepared = nil
		}
	}
	root, err := m.nextRoot(conf, prepared)
	if err != nil {
		return nil, 0, err
	}
	req.Roots = append(req.Roots, root)
	if active != nil {
		req.Roots = append(req.Roots, retireMTLSRoot(active, time.Now().UTC()))
	}
	_, index, err := m.srv.raftApply(structs.MTLSRootsUpsertRequestType|structs.IgnoreUnknownTypeFlag, req)
	if err != nil {
		return nil, 0, err
	}
	m.forgetSigners(root.ID)
	setMTLSPreparedGauge(false)
	m.logger.Info("rotated the certificate authority of the region on request", "root_id", root.ID, "was_prepared", prepared != nil)
	return root, index, nil
}

// prepare creates the next CA of the region: it enters the trust bundle and
// signs nothing until it is activated, so peers that trust the bundle of the
// region can take it first. A prepared CA of the configured trust domain is
// returned as it is.
func (m *mtlsCA) prepare() (*structs.MTLSRoot, uint64, error) {
	m.lock.Lock()
	defer m.lock.Unlock()

	if err := m.ready(); err != nil {
		return nil, 0, err
	}
	conf := m.srv.mtlsConfig()
	roots, err := m.srv.State().MTLSRoots(nil)
	if err != nil {
		return nil, 0, err
	}
	active, prepared, _, _ := mtlsSplitRoots(m.srv.Region(), roots)
	if active == nil {
		return nil, 0, structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the certificate authority of the region is not initialized yet")
	}
	if prepared != nil && prepared.TrustDomain == conf.TrustDomain {
		return prepared, prepared.ModifyIndex, nil
	}
	root, err := m.srv.generatePreparedMTLSRoot(conf.TrustDomain, conf.CACertTTL, time.Now().UTC())
	if err != nil {
		return nil, 0, err
	}
	req := &structs.MTLSRootsUpsertRequest{Roots: []*structs.MTLSRoot{root}}
	if prepared != nil {
		req.DeleteIDs = append(req.DeleteIDs, prepared.ID)
	}
	_, index, err := m.srv.raftApply(structs.MTLSRootsUpsertRequestType|structs.IgnoreUnknownTypeFlag, req)
	if err != nil {
		return nil, 0, err
	}
	m.forgetSigners(active.ID, root.ID)
	setMTLSPreparedGauge(true)
	m.logger.Info("prepared the next certificate authority of the region on request", "root_id", root.ID, "active_root_id", active.ID)
	return root, index, nil
}

// activate makes the prepared CA of the region the active one and retires
// the active one. A rootID that is not empty must name the prepared CA.
func (m *mtlsCA) activate(rootID string) (*structs.MTLSRoot, uint64, error) {
	m.lock.Lock()
	defer m.lock.Unlock()

	if err := m.ready(); err != nil {
		return nil, 0, err
	}
	roots, err := m.srv.State().MTLSRoots(nil)
	if err != nil {
		return nil, 0, err
	}
	active, prepared, _, _ := mtlsSplitRoots(m.srv.Region(), roots)
	if prepared == nil {
		return nil, 0, structs.NewErrRPCCodedf(http.StatusBadRequest, "no prepared certificate authority")
	}
	if rootID != "" && rootID != prepared.ID {
		return nil, 0, structs.NewErrRPCCodedf(http.StatusConflict, "the prepared certificate authority is %s, not %s", prepared.ID, rootID)
	}
	// A prepared root of another trust domain is never activated, as in
	// rotate and reconcile: it is dropped.
	if td := m.srv.mtlsConfig().TrustDomain; prepared.TrustDomain != td {
		drop := &structs.MTLSRootsUpsertRequest{DeleteIDs: []string{prepared.ID}}
		if _, _, err := m.srv.raftApply(structs.MTLSRootsUpsertRequestType|structs.IgnoreUnknownTypeFlag, drop); err != nil {
			return nil, 0, err
		}
		m.forgetSigners(mtlsRootIDs(active)...)
		setMTLSPreparedGauge(false)
		m.logger.Info("dropped the prepared certificate authority of another trust domain",
			"root_id", prepared.ID, "trust_domain", prepared.TrustDomain)
		return nil, 0, structs.NewErrRPCCodedf(http.StatusConflict,
			"the prepared certificate authority belongs to trust domain %s, not %s; it was dropped, prepare again", prepared.TrustDomain, td)
	}
	// Norca: a prepared root whose key can't be decrypted would sign
	// nothing once active.
	if _, err := m.signer(prepared); err != nil {
		if errors.Is(err, structs.ErrSealed) {
			return nil, 0, err
		}
		return nil, 0, structs.NewErrRPCCodedf(http.StatusConflict,
			"the prepared certificate authority %s can't be activated: %v", prepared.ID, mtlsKeyLostHint(err))
	}
	root := activateMTLSRoot(prepared)
	req := &structs.MTLSRootsUpsertRequest{Roots: []*structs.MTLSRoot{root}}
	if active != nil {
		req.Roots = append(req.Roots, retireMTLSRoot(active, time.Now().UTC()))
	}
	_, index, err := m.srv.raftApply(structs.MTLSRootsUpsertRequestType|structs.IgnoreUnknownTypeFlag, req)
	if err != nil {
		return nil, 0, err
	}
	m.forgetSigners(root.ID)
	setMTLSPreparedGauge(false)
	m.logger.Info("activated the prepared certificate authority of the region on request", "root_id", root.ID)
	return root, index, nil
}
