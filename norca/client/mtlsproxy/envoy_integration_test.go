// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// The tests in this file run a real Envoy binary. They are skipped when no
// envoy binary is on the PATH.

func envoyBinary(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("envoy")
	if err != nil {
		t.Skip("envoy is not on the PATH, skipping the Envoy integration test")
	}
	return path
}

// issueLeaf signs a workload certificate like the servers do.
func issueLeaf(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, namespace, service string) *Identity {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	id, err := url.Parse(structs.MTLSWorkloadSPIFFEID("global.norca", namespace, "job-"+service, "group"))
	must.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{id},
		DNSNames:     structs.MTLSServiceDNSNames(service, namespace, "global"),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	must.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	must.NoError(t, err)
	return &Identity{
		CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// echoServer answers every line with the line.
func echoServer(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// runEnvoy runs Envoy with the bootstrap file of dir until the test ends, and
// returns the file of its log.
func runEnvoy(t *testing.T, binary, dir string) string {
	t.Helper()
	level := os.Getenv("NORCA_TEST_ENVOY_LOG_LEVEL")
	if level == "" {
		level = "info"
	}
	// The log must not be in the configuration directory: Envoy watches it,
	// and at debug level it logs every file event, including those of its
	// own log, which feeds itself without end.
	logFile := filepath.Join(t.TempDir(), "envoy.log")
	out, err := os.Create(logFile)
	must.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, binary, "-c", filepath.Join(dir, BootstrapFile),
		"--disable-hot-restart", "-l", level)
	cmd.Stdout = out
	cmd.Stderr = out
	must.NoError(t, cmd.Start())
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
		_ = out.Close()
		if t.Failed() {
			b, _ := os.ReadFile(logFile)
			t.Logf("envoy log of %s:\n%s", dir, b)
		}
	})
	return logFile
}

// roundTrip sends a line through the upstream listener and returns whether
// it came back.
func roundTrip(port int) bool {
	ok, _ := roundTripErr(port)
	return ok
}

// roundTripErr is roundTrip with the reason of a failure.
func roundTripErr(port int) (bool, error) {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("hello\n")); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return false, fmt.Errorf("read %q: %w", line, err)
	}
	if line != "hello\n" {
		return false, fmt.Errorf("unexpected answer %q", line)
	}
	return true, nil
}

func TestEnvoy_SidecarToSidecar(t *testing.T) {
	ci.Parallel(t)
	binary := envoyBinary(t)

	caPEM, ca, caKey := testCA(t, "global.norca")
	// another region, with its own CA; the trust bundle of the region holds
	// only its own CA
	_, euCA, euKey := testCA(t, "global.norca")
	bundles, err := ParseBundle(caPEM)
	must.NoError(t, err)

	apiID := issueLeaf(t, ca, caKey, "default", "api")
	apiID.Bundles = bundles
	webID := issueLeaf(t, ca, caKey, "default", "web")
	webID.Bundles = bundles

	appPort := echoServer(t)
	inboundPort := freePort(t)
	upstreamPort := freePort(t)

	apiDir, webDir := t.TempDir(), t.TempDir()
	allow := []*structs.ServiceIntention{
		{Namespace: "default", SourceNamespace: "default", Source: "web", Destination: "api", Action: "allow"},
	}
	api := &Sidecar{
		NodeID: "api", Cluster: "api", ConfigDir: apiDir,
		Namespace: "default", Service: "api", Region: "global",
		InboundPort: inboundPort, AppAddress: "127.0.0.1", AppPort: appPort,
		Intentions: allow,
	}
	web := &Sidecar{
		NodeID: "web", Cluster: "web", ConfigDir: webDir,
		Namespace: "default", Service: "web", Region: "global",
		InboundPort: freePort(t), AppAddress: "127.0.0.1", AppPort: freePort(t),
		Upstreams: []Upstream{{
			Name: "api", LocalPort: upstreamPort, Namespace: "default", Service: "api",
			Endpoints: []Endpoint{{Address: "127.0.0.1", Port: inboundPort}},
		}},
	}

	apiWriter, webWriter := &Writer{Dir: apiDir}, &Writer{Dir: webDir}
	write := func(w *Writer, s *Sidecar, id *Identity) {
		files, err := s.Files(id)
		must.NoError(t, err)
		_, err = w.Write(files)
		must.NoError(t, err)
	}
	write(apiWriter, api, apiID)
	write(webWriter, web, webID)

	t.Run("validate", func(t *testing.T) {
		out, err := exec.Command(binary, "--mode", "validate", "-c", filepath.Join(apiDir, BootstrapFile)).CombinedOutput()
		must.NoError(t, err, must.Sprintf("%s", out))
	})

	runEnvoy(t, binary, apiDir)
	runEnvoy(t, binary, webDir)

	// allowed by the intention
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return roundTrip(upstreamPort) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("connection through the sidecars failed"))

	// removing the intention denies new connections (default deny)
	// without restarting Envoy
	api.Intentions = nil
	write(apiWriter, api, apiID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !roundTrip(upstreamPort) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the deny intention was not applied"))

	// and allowed again
	api.Intentions = allow
	write(apiWriter, api, apiID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return roundTrip(upstreamPort) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the allow intention was not applied again"))

	// a peer with a certificate of another service is not the upstream
	// the downstream asked for
	other := issueLeaf(t, ca, caKey, "default", "other")
	other.Bundles = bundles
	write(apiWriter, api, other)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !roundTrip(upstreamPort) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the server certificate was not verified"))

	// back to the right server certificate
	write(apiWriter, api, apiID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return roundTrip(upstreamPort) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the server certificate was not restored"))

	// a server certificate with the right name, signed by the CA of
	// another region, is refused: an upstream only trusts the CAs of its
	// own region
	otherRegion := issueLeaf(t, euCA, euKey, "default", "api")
	otherRegion.Bundles = bundles
	write(apiWriter, api, otherRegion)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !roundTrip(upstreamPort) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("a server certificate of another region's CA was accepted"))
	write(apiWriter, api, apiID)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return roundTrip(upstreamPort) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the server certificate was not restored again"))

	// a client certificate of a CA outside the trust bundle is rejected by
	// the inbound listener, even with the right names
	_, foreignCA, foreignKey := testCA(t, "global.norca")
	foreign := issueLeaf(t, foreignCA, foreignKey, "default", "web")
	foreign.Bundles = bundles
	write(webWriter, web, foreign)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !roundTrip(upstreamPort) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("a client certificate of an unknown CA was accepted"))
}

// rbacListenerBootstrap returns the bootstrap of an Envoy that a job runs
// itself, like the region link module's: a TLS listener whose first network
// filter is the RBAC filter of the RBAC file in dir (ECDS), then a TCP proxy
// to the application.
func rbacListenerBootstrap(dir string, port, appPort int, server *Identity, caPEM []byte) any {
	inline := func(b []byte) any { return map[string]any{"inline_string": string(b)} }
	return map[string]any{
		"node": map[string]any{"id": "rbac", "cluster": "rbac"},
		"static_resources": map[string]any{
			"listeners": []any{map[string]any{
				"name":    "imports",
				"address": socketAddress("127.0.0.1", port),
				"listener_filters": []any{map[string]any{
					"name": "envoy.filters.listener.tls_inspector",
					"typed_config": map[string]any{
						"@type": "type.googleapis.com/envoy.extensions.filters.listener.tls_inspector.v3.TlsInspector",
					},
				}},
				"filter_chains": []any{map[string]any{
					"transport_socket": transportSocket(map[string]any{
						"@type":                      typeDownstreamTLS,
						"require_client_certificate": true,
						"common_tls_context": map[string]any{
							"tls_certificates": []any{map[string]any{
								"certificate_chain": inline(server.CertPEM),
								"private_key":       inline(server.KeyPEM),
							}},
							"validation_context": map[string]any{"trusted_ca": inline(caPEM)},
						},
					}),
					"filters": []any{
						map[string]any{
							"name": RBACResourceName,
							"config_discovery": map[string]any{
								"config_source": map[string]any{
									"path_config_source": map[string]any{
										"path":              filepath.ToSlash(filepath.Join(dir, RBACFileName)),
										"watched_directory": map[string]any{"path": filepath.ToSlash(dir)},
									},
								},
								"type_urls": []any{typeRBAC},
							},
						},
						tcpProxy("imports", localAppCluster),
					},
				}},
			}},
			"clusters": []any{map[string]any{
				"name":            localAppCluster,
				"type":            "STATIC",
				"connect_timeout": connectTimeout,
				"load_assignment": loadAssignment("", localAppCluster, []Endpoint{{Address: "127.0.0.1", Port: appPort}}),
			}},
		},
	}
}

// tlsEcho sends a line over an established connection and returns an error
// unless it comes back.
func tlsEcho(conn net.Conn) error {
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("hello\n")); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read %q: %w", line, err)
	}
	if line != "hello\n" {
		return fmt.Errorf("unexpected answer %q", line)
	}
	return nil
}

// TestEnvoy_EnvoyRBAC runs an Envoy with the RBAC filter of an RBAC file, as
// a job with envoy_rbac services does: an allowed caller connects, a caller
// without an intention is closed, and after the intention is removed the
// next connection is refused while an open one keeps working.
func TestEnvoy_EnvoyRBAC(t *testing.T) {
	ci.Parallel(t)
	binary := envoyBinary(t)

	caPEM, ca, caKey := testCA(t, "global.norca")
	server := issueLeaf(t, ca, caKey, "default", "api")
	web := issueLeaf(t, ca, caKey, "default", "web")
	batch := issueLeaf(t, ca, caKey, "default", "batch")
	pool := x509.NewCertPool()
	must.True(t, pool.AppendCertsFromPEM(caPEM))

	rbacDir, bootDir := t.TempDir(), t.TempDir()
	api := RBACService{Namespace: "default", Service: "api", SNI: ServiceName("api", "default", "global")}
	allow := []*structs.ServiceIntention{
		{Namespace: "default", SourceNamespace: "default", Source: "web", Destination: "api", Action: "allow"},
	}
	writer := &Writer{Dir: rbacDir}
	writeRBAC := func(intentions []*structs.ServiceIntention) {
		t.Helper()
		b, err := RBACFile([]RBACService{api}, intentions, true)
		must.NoError(t, err)
		_, err = writer.Write(map[string][]byte{RBACFileName: b})
		must.NoError(t, err)
	}
	// the file exists before Envoy loads the listener
	writeRBAC(allow)

	port := freePort(t)
	bootstrap, err := marshal(rbacListenerBootstrap(rbacDir, port, echoServer(t), server, caPEM))
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(filepath.Join(bootDir, BootstrapFile), bootstrap, 0o600))

	t.Run("validate", func(t *testing.T) {
		out, err := exec.Command(binary, "--mode", "validate", "-c", filepath.Join(bootDir, BootstrapFile)).CombinedOutput()
		must.NoError(t, err, must.Sprintf("%s", out))
	})
	runEnvoy(t, binary, bootDir)

	dial := func(id *Identity) (net.Conn, error) {
		pair, err := tls.X509KeyPair(id.CertPEM, id.KeyPEM)
		if err != nil {
			return nil, err
		}
		return tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp",
			net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), &tls.Config{
				Certificates: []tls.Certificate{pair},
				RootCAs:      pool,
				ServerName:   api.SNI,
				MinVersion:   tls.VersionTLS12,
			})
	}
	connect := func(id *Identity) error {
		conn, err := dial(id)
		if err != nil {
			return err
		}
		defer conn.Close()
		return tlsEcho(conn)
	}

	// allowed by the intention
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error { return connect(web) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the allowed caller could not connect"))

	// a caller without an intention completes the handshake and is closed
	// by the RBAC filter
	must.Error(t, connect(batch), must.Sprint("a caller without an intention was allowed"))

	// a connection opened under the intention
	open, err := dial(web)
	must.NoError(t, err)
	defer open.Close()
	must.NoError(t, tlsEcho(open))

	// removing the intention refuses the next connection without
	// restarting Envoy
	writeRBAC(nil)
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return connect(web) != nil }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the removal of the intention was not applied"))

	// the connection opened before keeps working
	must.NoError(t, tlsEcho(open), must.Sprint("the open connection was closed"))

	// and allowed again
	writeRBAC(allow)
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error { return connect(web) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the intention was not applied again"))
	must.NoError(t, tlsEcho(open))
}

// linkTestCA is the link intermediate of a region and its key.
type linkTestCA struct {
	cert *x509.Certificate
	pem  []byte
	key  *ecdsa.PrivateKey
}

// newLinkTestCA has the link root sign the intermediate of region, with the
// name constraint of the region's link trust domain.
func newLinkTestCA(t *testing.T, rootPEM, rootKeyPEM []byte, region string) *linkTestCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	must.NoError(t, err)
	certPEM, err := linkca.SignIntermediate(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}),
		rootPEM, rootKeyPEM, region, time.Now())
	must.NoError(t, err)
	block, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	must.NoError(t, err)
	return &linkTestCA{cert: cert, pem: certPEM, key: key}
}

// leaf signs a link certificate like the servers do (a SPIFFE ID and no
// other name) and returns it with its chain, as the client writes
// link-cert.pem.
func (ca *linkTestCA) leaf(t *testing.T, spiffeID string) *Identity {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	id, err := url.Parse(spiffeID)
	must.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageKeyAgreement,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{id},
	}
	// CreateCertificate doesn't check the name constraints of the parent: it
	// signs whatever the template says, as a compromised region could.
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	must.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	must.NoError(t, err)
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), ca.pem...)
	return &Identity{
		CertPEM: chain,
		KeyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}

// linkListenerBootstrap returns the bootstrap of an Envoy with the inbound
// listener of a region link: it serves server's link certificate chain,
// verifies client certificates against the link root in rootPEM (the
// link-bundle.pem of the task) and admits only the exact SPIFFE ID peerID,
// then proxies to the application. The admin interface on adminPort shows
// the verification statistics.
func linkListenerBootstrap(port, adminPort, appPort int, server *Identity, rootPEM []byte, peerID string) any {
	inline := func(b []byte) any { return map[string]any{"inline_string": string(b)} }
	return map[string]any{
		"node":  map[string]any{"id": "link", "cluster": "link"},
		"admin": map[string]any{"address": socketAddress("127.0.0.1", adminPort)},
		"static_resources": map[string]any{
			"listeners": []any{map[string]any{
				"name":    "link_inbound",
				"address": socketAddress("127.0.0.1", port),
				"filter_chains": []any{map[string]any{
					"transport_socket": transportSocket(map[string]any{
						"@type":                      typeDownstreamTLS,
						"require_client_certificate": true,
						"common_tls_context": map[string]any{
							"tls_certificates": []any{map[string]any{
								"certificate_chain": inline(server.CertPEM),
								"private_key":       inline(server.KeyPEM),
							}},
							"validation_context": map[string]any{
								"trusted_ca": inline(rootPEM),
								"match_typed_subject_alt_names": []any{map[string]any{
									"san_type": "URI",
									"matcher":  map[string]any{"exact": peerID},
								}},
							},
						},
					}),
					"filters": []any{tcpProxy("link_inbound", localAppCluster)},
				}},
			}},
			"clusters": []any{map[string]any{
				"name":            localAppCluster,
				"type":            "STATIC",
				"connect_timeout": connectTimeout,
				"load_assignment": loadAssignment("", localAppCluster, []Endpoint{{Address: "127.0.0.1", Port: appPort}}),
			}},
		},
	}
}

// envoyCounters returns the counters of an Envoy's admin interface whose
// name contains filter, by the last part of their name.
func envoyCounters(adminPort int, filter string) (map[string]int, error) {
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/stats?filter=%s", adminPort, url.QueryEscape(filter)))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	counters := map[string]int{}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		name, value, ok := strings.Cut(scanner.Text(), ": ")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(value)
		if err != nil {
			continue
		}
		counters[name[strings.LastIndex(name, ".")+1:]] += n
	}
	return counters, scanner.Err()
}

// TestEnvoy_LinkConstraint checks that the name constraint of a link
// intermediate holds in Envoy: two regions' intermediates under one link
// root, and a listener that trusts the root and admits the exact SPIFFE ID of
// the us-east peer. The peer's certificate is admitted; eu-west's certificate
// of the same group is refused for its name; a certificate of eu-west's
// intermediate that claims the us-east identity is refused by the chain
// verification, as the constraint permits eu-west.link only.
func TestEnvoy_LinkConstraint(t *testing.T) {
	ci.Parallel(t)
	binary := envoyBinary(t)

	rootPEM, rootKeyPEM, err := linkca.CreateRoot(time.Now())
	must.NoError(t, err)
	usEast := newLinkTestCA(t, rootPEM, rootKeyPEM, "us-east")
	euWest := newLinkTestCA(t, rootPEM, rootKeyPEM, "eu-west")
	group := func(trustDomain, name string) string {
		return structs.MTLSWorkloadSPIFFEID(trustDomain, "default", "region-link", name)
	}
	peerID := group("us-east.link", "outbound")

	server := usEast.leaf(t, group("us-east.link", "inbound"))
	peer := usEast.leaf(t, peerID)
	otherRegion := euWest.leaf(t, group("eu-west.link", "outbound"))
	forged := euWest.leaf(t, peerID)
	otherGroup := usEast.leaf(t, group("us-east.link", "inbound"))

	roots := x509.NewCertPool()
	must.True(t, roots.AppendCertsFromPEM(rootPEM))
	// Go's verifier refuses the forged certificate for the constraint too.
	forgedPair, err := tls.X509KeyPair(forged.CertPEM, forged.KeyPEM)
	must.NoError(t, err)
	forgedLeaf, err := x509.ParseCertificate(forgedPair.Certificate[0])
	must.NoError(t, err)
	intermediates := x509.NewCertPool()
	intermediates.AddCert(euWest.cert)
	_, err = forgedLeaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates})
	var invalid x509.CertificateInvalidError
	must.ErrorAs(t, err, &invalid)
	must.Eq(t, x509.CANotAuthorizedForThisName, invalid.Reason)

	dir := t.TempDir()
	port, adminPort := freePort(t), freePort(t)
	bootstrap, err := marshal(linkListenerBootstrap(port, adminPort, echoServer(t), server, rootPEM, peerID))
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(filepath.Join(dir, BootstrapFile), bootstrap, 0o600))
	t.Run("validate", func(t *testing.T) {
		out, err := exec.Command(binary, "--mode", "validate", "-c", filepath.Join(dir, BootstrapFile)).CombinedOutput()
		must.NoError(t, err, must.Sprintf("%s", out))
	})
	runEnvoy(t, binary, dir)

	connect := func(id *Identity) error {
		pair, err := tls.X509KeyPair(id.CertPEM, id.KeyPEM)
		if err != nil {
			return err
		}
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp",
			net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), &tls.Config{
				Certificates: []tls.Certificate{pair},
				MinVersion:   tls.VersionTLS12,
				// A link certificate has no DNS name: VerifyConnection checks
				// the server's chain against the link root instead.
				InsecureSkipVerify: true, //nolint:gosec // verified in VerifyConnection
				VerifyConnection: func(cs tls.ConnectionState) error {
					pool := x509.NewCertPool()
					for _, c := range cs.PeerCertificates[1:] {
						pool.AddCert(c)
					}
					_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: pool})
					return err
				},
			})
		if err != nil {
			return err
		}
		defer conn.Close()
		return tlsEcho(conn)
	}
	failures := func() map[string]int {
		t.Helper()
		counters, err := envoyCounters(adminPort, "ssl.fail_verify")
		must.NoError(t, err)
		return counters
	}

	// the peer is admitted
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error { return connect(peer) }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("the peer's link certificate was refused"))

	// eu-west's certificate of the same group: refused for its name
	before := failures()
	must.Error(t, connect(otherRegion), must.Sprint("the certificate of another region was admitted"))
	waitForCounter := func(name string, want int) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool { return failures()[name] == want }),
			wait.Timeout(5*time.Second),
			wait.Gap(100*time.Millisecond),
		), must.Sprintf("counter %s is not %d: %v", name, want, failures()))
	}
	waitForCounter("fail_verify_san", before["fail_verify_san"]+1)
	must.Eq(t, before["fail_verify_error"], failures()["fail_verify_error"])

	// eu-west's intermediate signing the us-east identity: the SAN matches,
	// the chain verification refuses it for the name constraint
	before = failures()
	must.Error(t, connect(forged), must.Sprint("a certificate outside the name constraint was admitted"))
	waitForCounter("fail_verify_error", before["fail_verify_error"]+1)
	must.Eq(t, before["fail_verify_san"], failures()["fail_verify_san"])

	// another group of the right region: the exact identity is required
	must.Error(t, connect(otherGroup), must.Sprint("another group of the peer region was admitted"))

	// and the peer still is
	must.NoError(t, connect(peer))
}

// moveInto writes a file the way the mtls hook and the templates do: into a
// temporary file of the same directory, then renamed over the old one, so
// that Envoy's watched_directory sees one move.
func moveInto(t *testing.T, dir, name string, contents []byte) {
	t.Helper()
	tmp := filepath.Join(dir, "."+name+".tmp")
	must.NoError(t, os.WriteFile(tmp, contents, 0o600))
	must.NoError(t, os.Rename(tmp, filepath.Join(dir, name)))
}

// linkSDSFiles writes the SDS files of the region-link module's link
// Envoys into envoyDir: the link certificate and the link bundle as secrets
// read from the files of the mtls directory, read again when a file is
// moved into it.
func linkSDSFiles(t *testing.T, envoyDir, mtlsDir string) {
	t.Helper()
	secret := func(s map[string]any) []byte {
		b, err := marshal(map[string]any{"resources": []any{s}})
		must.NoError(t, err)
		return b
	}
	moveInto(t, envoyDir, "sds-link-cert.json", secret(map[string]any{
		"@type": typeSecret,
		"name":  "link",
		"tls_certificate": map[string]any{
			"certificate_chain": map[string]any{"filename": filepath.Join(mtlsDir, "link-cert.pem")},
			"private_key":       map[string]any{"filename": filepath.Join(mtlsDir, "link-key.pem")},
			"watched_directory": map[string]any{"path": mtlsDir},
		},
	}))
	moveInto(t, envoyDir, "sds-link-bundle.json", secret(map[string]any{
		"@type": typeSecret,
		"name":  "link-bundle",
		"validation_context": map[string]any{
			"trusted_ca":        map[string]any{"filename": filepath.Join(mtlsDir, "link-bundle.pem")},
			"watched_directory": map[string]any{"path": mtlsDir},
		},
	}))
}

// linkSDSListenerBootstrap is linkListenerBootstrap with the certificate and
// the bundle read through the SDS files of linkSDSFiles, as the inbound link
// Envoy of the region-link module reads them.
func linkSDSListenerBootstrap(envoyDir string, port, adminPort, appPort int, peerID string) any {
	sds := func(file string) any {
		return map[string]any{
			"path_config_source":   map[string]any{"path": filepath.Join(envoyDir, file)},
			"resource_api_version": "V3",
		}
	}
	return map[string]any{
		"node":  map[string]any{"id": "link", "cluster": "link"},
		"admin": map[string]any{"address": socketAddress("127.0.0.1", adminPort)},
		"static_resources": map[string]any{
			"listeners": []any{map[string]any{
				"name":    "link_inbound",
				"address": socketAddress("127.0.0.1", port),
				"filter_chains": []any{map[string]any{
					"transport_socket": transportSocket(map[string]any{
						"@type":                      typeDownstreamTLS,
						"require_client_certificate": true,
						"common_tls_context": map[string]any{
							"tls_certificate_sds_secret_configs": []any{map[string]any{
								"name": "link", "sds_config": sds("sds-link-cert.json"),
							}},
							"combined_validation_context": map[string]any{
								"default_validation_context": map[string]any{
									"match_typed_subject_alt_names": []any{map[string]any{
										"san_type": "URI",
										"matcher":  map[string]any{"exact": peerID},
									}},
								},
								"validation_context_sds_secret_config": map[string]any{
									"name": "link-bundle", "sds_config": sds("sds-link-bundle.json"),
								},
							},
						},
					}),
					"filters": []any{tcpProxy("link_inbound", localAppCluster)},
				}},
			}},
			"clusters": []any{map[string]any{
				"name":            localAppCluster,
				"type":            "STATIC",
				"connect_timeout": connectTimeout,
				"load_assignment": loadAssignment("", localAppCluster, []Endpoint{{Address: "127.0.0.1", Port: appPort}}),
			}},
		},
	}
}

// writeLinkPair writes a link certificate and its key into the mtls
// directory with the writer of the mtls hook.
func writeLinkPair(t *testing.T, w *FileSetWriter, id *Identity) {
	t.Helper()
	must.NoError(t, w.Write("link", "", []File{
		{Name: "link-key.pem", Contents: id.KeyPEM},
		{Name: "link-cert.pem", Contents: id.CertPEM},
	}))
}

// failedReloads returns the lines of an Envoy log that report a certificate
// reload Envoy refused, such as a key that doesn't match its certificate
// (KEY_VALUES_MISMATCH), or a rejected configuration.
func failedReloads(t *testing.T, logFile string) []string {
	t.Helper()
	b, err := os.ReadFile(logFile)
	must.NoError(t, err)
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, "KEY_VALUES_MISMATCH") || strings.Contains(line, "Failed to reload") ||
			strings.Contains(line, "rejected") {
			out = append(out, line)
		}
	}
	return out
}

// TestEnvoy_LinkSDSRenewal runs the inbound link Envoy of the region-link
// module with its certificate and bundle read through SDS files, and
// changes the files with the writer of the mtls hook: link files of an
// older client (regular files), then renewed link leaves (each from a
// renewed intermediate) are served to new connections, and a second root
// added to link-bundle.pem admits a peer of that root, all without a
// restart, while a connection opened before keeps working. Envoy refuses no
// reload on the way: each renewal is one move into the directory, so Envoy
// never reads the new key with the old certificate.
func TestEnvoy_LinkSDSRenewal(t *testing.T) {
	ci.Parallel(t)
	binary := envoyBinary(t)

	rootPEM, rootKeyPEM, err := linkca.CreateRoot(time.Now())
	must.NoError(t, err)
	usEast := newLinkTestCA(t, rootPEM, rootKeyPEM, "us-east")
	group := func(name string) string {
		return structs.MTLSWorkloadSPIFFEID("us-east.link", "default", "region-link", name)
	}
	peerID := group("outbound")
	server, peer := usEast.leaf(t, group("inbound")), usEast.leaf(t, peerID)

	// The files of an older client: regular files, the key first.
	mtlsDir, envoyDir, bootDir := t.TempDir(), t.TempDir(), t.TempDir()
	moveInto(t, mtlsDir, "link-bundle.pem", rootPEM)
	moveInto(t, mtlsDir, "link-key.pem", server.KeyPEM)
	moveInto(t, mtlsDir, "link-cert.pem", server.CertPEM)
	linkSDSFiles(t, envoyDir, mtlsDir)
	files := &FileSetWriter{Dir: mtlsDir}

	port, adminPort := freePort(t), freePort(t)
	bootstrap, err := marshal(linkSDSListenerBootstrap(envoyDir, port, adminPort, echoServer(t), peerID))
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(filepath.Join(bootDir, BootstrapFile), bootstrap, 0o600))
	t.Run("validate", func(t *testing.T) {
		out, err := exec.Command(binary, "--mode", "validate", "-c", filepath.Join(bootDir, BootstrapFile)).CombinedOutput()
		must.NoError(t, err, must.Sprintf("%s", out))
	})
	logFile := runEnvoy(t, binary, bootDir)

	// The client trusts both roots of the test: what is checked is what
	// Envoy serves and admits.
	secondRootPEM, secondRootKeyPEM, err := linkca.CreateRoot(time.Now())
	must.NoError(t, err)
	roots := x509.NewCertPool()
	must.True(t, roots.AppendCertsFromPEM(rootPEM))
	must.True(t, roots.AppendCertsFromPEM(secondRootPEM))
	dial := func(id *Identity) (*tls.Conn, error) {
		pair, err := tls.X509KeyPair(id.CertPEM, id.KeyPEM)
		if err != nil {
			return nil, err
		}
		return tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp",
			net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), &tls.Config{
				Certificates:       []tls.Certificate{pair},
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: true, //nolint:gosec // verified in VerifyConnection
				VerifyConnection: func(cs tls.ConnectionState) error {
					pool := x509.NewCertPool()
					for _, c := range cs.PeerCertificates[1:] {
						pool.AddCert(c)
					}
					_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: pool})
					return err
				},
			})
	}
	// served returns the serial number of the leaf Envoy serves to a new
	// connection of id, after a round trip through the link.
	served := func(id *Identity) (*big.Int, error) {
		conn, err := dial(id)
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		if err := tlsEcho(conn); err != nil {
			return nil, err
		}
		return conn.ConnectionState().PeerCertificates[0].SerialNumber, nil
	}
	serial := func(id *Identity) *big.Int {
		t.Helper()
		block, _ := pem.Decode(id.CertPEM)
		cert, err := x509.ParseCertificate(block.Bytes)
		must.NoError(t, err)
		return cert.SerialNumber
	}
	waitServed := func(id, want *Identity, msg string) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error {
				got, err := served(id)
				if err != nil {
					return err
				}
				if got.Cmp(serial(want)) != 0 {
					return fmt.Errorf("Envoy serves the leaf %v, not %v", got, serial(want))
				}
				return nil
			}),
			wait.Timeout(20*time.Second),
			wait.Gap(200*time.Millisecond),
		), must.Sprint(msg))
	}

	waitServed(peer, server, "the peer's link certificate was refused, or another leaf was served")

	// a connection opened before the changes
	open, err := dial(peer)
	must.NoError(t, err)
	defer open.Close()
	must.NoError(t, tlsEcho(open))

	// Renewals: each a new intermediate of the same root and a new leaf,
	// written as the hook writes them. The first one replaces the regular
	// files of the older client by the links first.
	var renewed *Identity
	for i := range 12 {
		renewed = newLinkTestCA(t, rootPEM, rootKeyPEM, "us-east").leaf(t, group("inbound"))
		writeLinkPair(t, files, renewed)
		waitServed(peer, renewed, fmt.Sprintf("Envoy does not serve the link leaf of renewal %d", i+1))
		must.NoError(t, tlsEcho(open), must.Sprintf("the open connection was closed by renewal %d", i+1))
	}

	// A second root in the bundle: a peer whose intermediate it signed is
	// refused before and admitted after, without a restart; the peer of the
	// first root stays admitted.
	second := newLinkTestCA(t, secondRootPEM, secondRootKeyPEM, "us-east").leaf(t, peerID)
	_, err = served(second)
	must.Error(t, err, must.Sprint("a peer of a root outside link-bundle.pem was admitted"))
	must.NoError(t, files.WriteFile("link-bundle.pem", "", append(append([]byte{}, rootPEM...), secondRootPEM...)))
	waitServed(second, renewed, "the root added to link-bundle.pem was not applied")
	_, err = served(peer)
	must.NoError(t, err, must.Sprint("the peer of the first root was refused after the bundle change"))
	must.NoError(t, tlsEcho(open), must.Sprint("the open connection was closed by the bundle change"))

	// Envoy refused no reload: no KEY_VALUES_MISMATCH in its log, and its
	// secrets counted no failed key rotation and no rejected update.
	must.SliceEmpty(t, failedReloads(t, logFile), must.Sprint("Envoy refused a reload of the link files"))
	counters, err := envoyCounters(adminPort, `^sds\.`)
	must.NoError(t, err)
	t.Logf("sds counters: %v", counters)
	must.MapContainsKey(t, counters, "key_rotation_failed")
	must.Zero(t, counters["key_rotation_failed"], must.Sprint("a reload of the link files failed"))
	must.Zero(t, counters["update_rejected"], must.Sprint("an SDS update was rejected"))
}

// countingEcho is echoServer that counts the connections it accepted.
func countingEcho(t *testing.T) (int, *atomic.Int64) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	var accepted atomic.Int64
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port, &accepted
}

// importCDS returns the CDS file of one import of the region-link module's
// outbound Envoy: a DNS cluster (Envoy's cluster extension, an IP address
// resolves to itself) with one endpoint per gateway address and the TCP
// health check of the module.
func importCDS(t *testing.T, ports ...int) []byte {
	t.Helper()
	endpoints := make([]any, 0, len(ports))
	for _, p := range ports {
		endpoints = append(endpoints, map[string]any{"endpoint": map[string]any{"address": socketAddress("127.0.0.1", p)}})
	}
	b, err := marshal(map[string]any{"resources": []any{map[string]any{
		"@type": typeCluster,
		"name":  "import_eu_kv",
		"cluster_type": map[string]any{
			"name": "envoy.cluster.dns",
			"typed_config": map[string]any{
				"@type":                            "type.googleapis.com/envoy.extensions.clusters.dns.v3.DnsCluster",
				"dns_refresh_rate":                 "5s",
				"dns_lookup_family":                "V4_ONLY",
				"all_addresses_in_single_endpoint": false,
			},
		},
		"connect_timeout": connectTimeout,
		"load_assignment": map[string]any{
			"cluster_name": "import_eu_kv",
			"endpoints":    []any{map[string]any{"lb_endpoints": endpoints}},
		},
		"health_checks": []any{map[string]any{
			"timeout":             "5s",
			"interval":            "1s",
			"unhealthy_threshold": 2,
			"healthy_threshold":   1,
			"tcp_health_check":    map[string]any{},
		}},
	}}})
	must.NoError(t, err)
	return b
}

// TestEnvoy_LinkGatewayRemovalKeepsConnection runs the import cluster of the
// region-link module's outbound Envoy from a CDS file with two gateways,
// holds a connection through one, and rewrites the file without that
// gateway, as a change of the import's addresses does: the held connection
// keeps working, and new connections reach the other gateway only.
func TestEnvoy_LinkGatewayRemovalKeepsConnection(t *testing.T) {
	ci.Parallel(t)
	binary := envoyBinary(t)

	portA, acceptedA := countingEcho(t)
	portB, acceptedB := countingEcho(t)

	xdsDir, bootDir := t.TempDir(), t.TempDir()
	moveInto(t, xdsDir, "cds.json", importCDS(t, portA, portB))

	port, adminPort := freePort(t), freePort(t)
	bootstrap, err := marshal(map[string]any{
		"node":  map[string]any{"id": "outbound", "cluster": "outbound"},
		"admin": map[string]any{"address": socketAddress("127.0.0.1", adminPort)},
		"dynamic_resources": map[string]any{
			"cds_config": map[string]any{
				"path_config_source": map[string]any{
					"path":              filepath.Join(xdsDir, "cds.json"),
					"watched_directory": map[string]any{"path": xdsDir},
				},
				"resource_api_version": "V3",
			},
		},
		"static_resources": map[string]any{
			"listeners": []any{map[string]any{
				"name":          "imports",
				"address":       socketAddress("127.0.0.1", port),
				"filter_chains": []any{map[string]any{"filters": []any{tcpProxy("import_eu_kv", "import_eu_kv")}}},
			}},
		},
	})
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(filepath.Join(bootDir, BootstrapFile), bootstrap, 0o600))
	t.Run("validate", func(t *testing.T) {
		out, err := exec.Command(binary, "--mode", "validate", "-c", filepath.Join(bootDir, BootstrapFile)).CombinedOutput()
		must.NoError(t, err, must.Sprintf("%s", out))
	})
	runEnvoy(t, binary, bootDir)

	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error { _, err := roundTripErr(port); return err }),
		wait.Timeout(20*time.Second),
		wait.Gap(200*time.Millisecond),
	), must.Sprint("no connection reached a gateway"))

	// Hold a connection and find the gateway that carries it: the one whose
	// count of accepted connections grew.
	beforeA, beforeB := acceptedA.Load(), acceptedB.Load()
	held, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	must.NoError(t, err)
	defer held.Close()
	must.NoError(t, tlsEcho(held))
	removedPort, kept, removed := portB, acceptedA, acceptedB
	if acceptedA.Load() > beforeA {
		removedPort, kept, removed = portA, acceptedB, acceptedA
	}
	must.Eq(t, beforeA+beforeB+1, acceptedA.Load()+acceptedB.Load(), must.Sprint("the held connection was not counted once"))
	keptPort := portA + portB - removedPort

	updates := func() int {
		counters, err := envoyCounters(adminPort, "cluster_manager.cds.update_success")
		must.NoError(t, err)
		return counters["update_success"]
	}
	before := updates()
	moveInto(t, xdsDir, "cds.json", importCDS(t, keptPort))
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return updates() > before }),
		wait.Timeout(20*time.Second),
		wait.Gap(100*time.Millisecond),
	), must.Sprint("Envoy did not apply the CDS file without the gateway"))

	// New connections reach the kept gateway only.
	removedBefore, keptBefore := removed.Load(), kept.Load()
	for range 5 {
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error { _, err := roundTripErr(port); return err }),
			wait.Timeout(20*time.Second),
			wait.Gap(200*time.Millisecond),
		), must.Sprint("no new connection after the removal"))
	}
	must.Eq(t, removedBefore, removed.Load(), must.Sprint("a new connection reached the removed gateway"))
	must.Greater(t, keptBefore, kept.Load())

	// The connection through the removed gateway keeps working.
	must.NoError(t, tlsEcho(held), must.Sprint("the held connection was closed by the removal of its gateway"))
}
