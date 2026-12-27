// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hashicorp/logutils"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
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
	r := &reloadTest{T: t, agent: agent, file: filepath.Join(t.TempDir(), "agent.hcl")}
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
	text := fmt.Sprintf("log_level = %q\ntls {\n http = true\n rpc = true\n ca_file = %q\n%s\n}\n", logLevel, reloadTestCA, settings)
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
