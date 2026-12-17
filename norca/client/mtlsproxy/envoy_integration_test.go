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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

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

func runEnvoy(t *testing.T, binary, dir string) {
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
