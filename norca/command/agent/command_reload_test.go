// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/logutils"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/version"
)

const (
	reloadTestCA         = "../../helper/tlsutil/testdata/norca-agent-ca.pem"
	reloadTestCert       = "../../helper/tlsutil/testdata/global-server-norca.pem"
	reloadTestKey        = "../../helper/tlsutil/testdata/global-server-norca-key.pem"
	reloadTestClientCert = "../../helper/tlsutil/testdata/global-client-norca.pem"
	reloadTestClientKey  = "../../helper/tlsutil/testdata/global-client-norca-key.pem"
)

// reloadTest is a running agent with TLS and the command that reloads it from
// a file.
type reloadTest struct {
	*testing.T
	agent *TestAgent
	cmd   *Command
	file  string
	ca    string // the ca_file of the next reload
}

func newReloadTest(t *testing.T) *reloadTest {
	agent := NewTestAgent(t, t.Name(), func(c *Config) {
		c.LogLevel = "INFO"
		// The tests make many connections from one address.
		c.Limits.HTTPMaxConnsPerClient = pointer.Of(0)
		c.TLSConfig = &config.TLSConfig{
			EnableHTTP: true, EnableRPC: true,
			CAFile: reloadTestCA, CertFile: reloadTestCert, KeyFile: reloadTestKey,
		}
	})
	t.Cleanup(agent.Shutdown)
	r := &reloadTest{T: t, agent: agent, file: filepath.Join(t.TempDir(), "agent.hcl"), ca: reloadTestCA}
	r.cmd = &Command{
		Ui:          cli.NewMockUi(),
		Version:     version.GetVersion(),
		args:        []string{"-dev", "-config", r.file},
		agent:       agent.Agent,
		httpServers: agent.Servers,
		logFilter:   LevelFilter(),
	}
	r.cmd.logFilter.SetMinLevel(logutils.LogLevel("INFO"))
	return r
}

// reload reloads the agent with TLS and the given settings of the tls block.
func (r *reloadTest) reload(logLevel, settings string) {
	r.Helper()
	text := fmt.Sprintf("log_level = %q\ntls {\n http = true\n rpc = true\n ca_file = %q\n%s\n}\n", logLevel, r.ca, settings)
	must.NoError(r, os.WriteFile(r.file, []byte(text), 0o600))
	r.cmd.handleReload()
}

func reloadTestPair(cert, key string) string {
	return fmt.Sprintf(" cert_file = %q\n key_file = %q\n", cert, key)
}

// dial returns a TLS connection to the HTTP listener, over which a request
// has been answered.
func (r *reloadTest) dial(conf *tls.Config) (net.Conn, error) {
	pem, err := os.ReadFile(reloadTestCA)
	must.NoError(r, err)
	conf = conf.Clone()
	conf.RootCAs = x509.NewCertPool()
	conf.RootCAs.AppendCertsFromPEM(pem)
	conf.ServerName = "server.global.norca"

	conn, err := tls.Dial("tcp", r.agent.Server.Addr, conf)
	if err != nil {
		return nil, err
	}
	must.NoError(r, conn.SetDeadline(time.Now().Add(30*time.Second)))
	if err := request(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	r.Cleanup(func() { _ = conn.Close() })
	return conn, nil
}

func request(conn net.Conn) error {
	if _, err := conn.Write([]byte("GET /v1/status/leader HTTP/1.1\r\nHost: norca\r\n\r\n")); err != nil {
		return err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// A reload applies each setting of the tls block, for HTTP and for RPC, and
// the HTTP listener accepts connections all the time.
func TestCommand_HandleReload_TLSSettings(t *testing.T) {
	ci.Parallel(t)
	r := newReloadTest(t)
	pair := reloadTestPair(reloadTestCert, reloadTestKey)
	clientPair, err := tls.LoadX509KeyPair(reloadTestClientCert, reloadTestClientKey)
	must.NoError(t, err)
	withCert := &tls.Config{Certificates: []tls.Certificate{clientPair}}

	before, err := r.dial(&tls.Config{})
	must.NoError(t, err)

	// No connection is refused while the agent reloads.
	stop, refused := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				refused <- nil
				return
			default:
			}
			conn, err := net.DialTimeout("tcp", r.agent.Server.Addr, 10*time.Second)
			if err != nil {
				refused <- err
				return
			}
			_ = conn.Close()
			time.Sleep(time.Millisecond)
		}
	}()

	// verify_https_client: a connection without a certificate, old or new,
	// has no answer any more.
	r.reload("INFO", pair+" verify_https_client = true")
	must.Error(t, request(before))
	_, err = r.dial(&tls.Config{})
	must.Error(t, err)
	during, err := r.dial(withCert)
	must.NoError(t, err)

	// verify_server_hostname is of RPC only: HTTP goes on.
	must.False(t, r.agent.Agent.server.GetConfig().TLSConfig.VerifyServerHostname)
	r.reload("INFO", pair+" verify_https_client = true\n verify_server_hostname = true")
	must.True(t, r.agent.GetConfig().TLSConfig.VerifyServerHostname)
	must.True(t, r.agent.Agent.client.GetConfig().TLSConfig.VerifyServerHostname)
	must.NoError(t, request(during))

	// tls_min_version
	tls11 := withCert.Clone()
	tls11.MinVersion, tls11.MaxVersion = tls.VersionTLS11, tls.VersionTLS11
	_, err = r.dial(tls11)
	must.Error(t, err)
	r.reload("INFO", pair+` verify_https_client = true
 tls_min_version = "tls11"
 tls_cipher_suites = "TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256"`)
	_, err = r.dial(tls11)
	must.NoError(t, err)

	// tls_cipher_suites
	r.reload("INFO", pair+" verify_https_client = true\n tls_cipher_suites = \"TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256\"")
	suite := withCert.Clone()
	suite.MaxVersion, suite.CipherSuites = tls.VersionTLS12, []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384}
	_, err = r.dial(suite)
	must.Error(t, err)
	suite.CipherSuites = []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256}
	_, err = r.dial(suite)
	must.NoError(t, err)

	// And back.
	r.reload("INFO", pair)
	last, err := r.dial(&tls.Config{})
	must.NoError(t, err)

	// A new certificate ends no connection.
	r.reload("INFO", reloadTestPair(reloadTestClientCert, reloadTestClientKey))
	must.Eq(t, reloadTestClientCert, r.agent.GetConfig().TLSConfig.CertFile)
	must.NoError(t, request(last))

	close(stop)
	must.NoError(t, <-refused)
}

// reloadTestAuthority is a CA of the clients of the HTTP API, with a client that has a
// certificate of it.
type reloadTestAuthority struct {
	pem    string
	client *tls.Config
}

func newReloadTestAuthority(t *testing.T, name string) *reloadTestAuthority {
	t.Helper()
	ca, caKey, err := tlsutil.GenerateCA(tlsutil.CAOpts{
		Name: name, Days: 1, Country: "HU", PostalCode: "1", Province: "P", Locality: "L",
		StreetAddress: "S", Organization: "O", OrganizationalUnit: "U",
	})
	must.NoError(t, err)
	signer, err := tlsutil.ParseSigner(caKey)
	must.NoError(t, err)
	cert, key, err := tlsutil.GenerateCert(tlsutil.CertOpts{
		CA: ca, Signer: signer, Name: "client.global.norca", Days: 1,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	must.NoError(t, err)
	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	must.NoError(t, err)
	return &reloadTestAuthority{pem: ca, client: &tls.Config{Certificates: []tls.Certificate{pair}}}
}

// hijack returns a connection that a handler has taken over, as for an exec session. What
// is written to it comes back.
func (r *reloadTest) hijack(conf *tls.Config) net.Conn {
	r.Helper()
	conn, err := r.dial(conf)
	must.NoError(r, err)
	_, err = conn.Write([]byte("GET /test/echo HTTP/1.1\r\nHost: norca\r\n\r\n"))
	must.NoError(r, err)
	must.NoError(r, echo(conn))
	return conn
}

// mustClose waits until use of a connection fails: the reload does not wait for the end of
// the connections that it closes.
func mustClose(t *testing.T, use func() error) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return use() != nil }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond),
	))
}

func echo(conn net.Conn) error {
	if _, err := conn.Write([]byte("x")); err != nil {
		return err
	}
	_, err := conn.Read(make([]byte, 1))
	return err
}

// With verify_https_client, a reload closes the open connections whose client certificate
// the new configuration refuses, also those of exec sessions. The others go on.
func TestCommand_HandleReload_ClientCertificates(t *testing.T) {
	ci.Parallel(t)
	r := newReloadTest(t)
	r.agent.Server.mux.HandleFunc("/test/echo", func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, buf)
	})
	pair := reloadTestPair(reloadTestCert, reloadTestKey) + " verify_https_client = true\n"
	stays, removed, distrusted := newReloadTestAuthority(t, "stays"), newReloadTestAuthority(t, "removed"), newReloadTestAuthority(t, "distrusted")
	agentCA, err := os.ReadFile(reloadTestCA)
	must.NoError(t, err)
	r.ca = filepath.Join(t.TempDir(), "ca.pem")
	trust := func(authorities ...*reloadTestAuthority) {
		text := string(agentCA)
		for _, a := range authorities {
			text += a.pem
		}
		must.NoError(t, os.WriteFile(r.ca, []byte(text), 0o600))
	}

	// An exec session without a certificate, and then one is needed.
	without := r.hijack(&tls.Config{})
	trust(stays, removed, distrusted)
	r.reload("INFO", pair)
	mustClose(t, func() error { return echo(without) })

	type conns struct{ request, exec net.Conn }
	open := func(a *reloadTestAuthority) conns {
		conn, err := r.dial(a.client)
		must.NoError(t, err)
		return conns{request: conn, exec: r.hijack(a.client)}
	}
	goOn := func(c conns) {
		t.Helper()
		must.NoError(t, request(c.request))
		must.NoError(t, echo(c.exec))
	}
	closed := func(c conns) {
		t.Helper()
		mustClose(t, func() error { return request(c.request) })
		mustClose(t, func() error { return echo(c.exec) })
	}
	staysConns, removedConns, distrustedConns := open(stays), open(removed), open(distrusted)

	// The CA of a client is no longer in the file.
	trust(stays, distrusted)
	r.reload("INFO", pair)
	closed(removedConns)
	goOn(staysConns)
	goOn(distrustedConns)

	// The CA of a client is distrusted. The connections are from before the last reload.
	list := filepath.Join(t.TempDir(), "distrusted.pem")
	must.NoError(t, os.WriteFile(list, []byte(distrusted.pem), 0o600))
	r.reload("INFO", pair+fmt.Sprintf(" distrusted_ca_file = %q\n", list))
	closed(distrustedConns)
	goOn(staysConns)
}

// A change of a setting closes the open connections, also those from before an earlier
// reload that changed the certificates only.
func TestCommand_HandleReload_ConnectionsOfEarlierReloads(t *testing.T) {
	ci.Parallel(t)
	r := newReloadTest(t)
	conn, err := r.dial(&tls.Config{})
	must.NoError(t, err)
	r.reload("INFO", reloadTestPair(reloadTestClientCert, reloadTestClientKey))
	must.NoError(t, request(conn))
	r.reload("INFO", reloadTestPair(reloadTestClientCert, reloadTestClientKey)+" tls_min_version = \"tls11\"")
	must.Error(t, request(conn))
}

// When something in the new configuration can not be used, nothing of it is
// applied.
func TestCommand_HandleReload_FailsWhole(t *testing.T) {
	ci.Parallel(t)
	r := newReloadTest(t)
	conn, err := r.dial(&tls.Config{})
	must.NoError(t, err)
	settings := r.agent.GetConfig().TLSConfig
	certificate := settings.GetKeyLoader().GetCertificate()

	newPair := reloadTestPair(reloadTestClientCert, reloadTestClientKey)
	for name, text := range map[string]string{
		"version":                 newPair + ` verify_https_client = true` + "\n" + ` tls_min_version = "tls99"`,
		"cipher":                  newPair + ` verify_https_client = true` + "\n" + ` tls_cipher_suites = "none"`,
		"cipher of another key":   newPair + ` tls_cipher_suites = "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"`,
		"pair does not match":     reloadTestPair(reloadTestClientCert, reloadTestKey) + " verify_server_hostname = true",
		"no certificate":          " verify_server_hostname = true",
		"distrusted CAs not read": newPair + ` distrusted_ca_file = "missing.pem"`,
	} {
		r.reload("TRACE", text)
		must.True(t, settings == r.agent.GetConfig().TLSConfig, must.Sprint(name))
		must.True(t, certificate == settings.GetKeyLoader().GetCertificate(), must.Sprint(name))
		must.Eq(t, "INFO", r.agent.GetConfig().LogLevel, must.Sprint(name))
		must.Eq(t, logutils.LogLevel("INFO"), r.cmd.logFilter.MinLevel, must.Sprint(name))
		must.NoError(t, request(conn), must.Sprint(name))
		_, err := r.dial(&tls.Config{})
		must.NoError(t, err, must.Sprint(name))
	}
}
