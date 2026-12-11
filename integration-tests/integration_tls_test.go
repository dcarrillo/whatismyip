package integrationtests

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/require"
)

func TestTLSNegotiation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	t.Setenv("GODEBUG", "")

	dir := t.TempDir()
	binary := filepath.Join(dir, "whatismyip")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd")
	build.Dir = ".."
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)

	modes := []struct {
		name        string
		requirePQC  bool
		enableHTTP3 bool
	}{
		{name: "default", enableHTTP3: true},
		{name: "strict", requirePQC: true, enableHTTP3: true},
		{name: "strict tcp only", requirePQC: true},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			fixture := newTLSFixture(t)
			flags := []string{
				fmt.Sprintf("-require-pqc=%t", mode.requirePQC),
				fmt.Sprintf("-enable-http3=%t", mode.enableHTTP3),
			}
			url, process := startTLSService(t, binary, fixture, flags)
			waitForTLSService(t, url, fixture, mode.enableHTTP3)
			testTLSNegotiation(t, url, fixture.roots, mode.requirePQC, mode.enableHTTP3)

			if mode.requirePQC && mode.enableHTTP3 {
				t.Run("after reload", func(t *testing.T) {
					replacement := newTLSFixture(t)
					require.NoError(t, os.Rename(replacement.certPath, fixture.certPath))
					require.NoError(t, os.Rename(replacement.keyPath, fixture.keyPath))
					require.NoError(t, process.Signal(syscall.SIGHUP))

					waitForTLSService(t, url, replacement, true)
					testTLSNegotiation(t, url, replacement.roots, true, true)
				})
			}
		})
	}
}

func testTLSNegotiation(
	t *testing.T,
	url string,
	roots *x509.CertPool,
	requirePQC bool,
	enableHTTP3 bool,
) {
	t.Helper()
	type handshakeCase struct {
		name        string
		version     uint16
		groups      []tls.CurveID
		want        tls.CurveID
		strictError string
	}
	tests := []handshakeCase{
		{
			name:    "hybrid only",
			version: tls.VersionTLS13,
			groups:  []tls.CurveID{tls.X25519MLKEM768},
			want:    tls.X25519MLKEM768,
		},
		{
			name:    "hybrid and classical",
			version: tls.VersionTLS13,
			groups:  []tls.CurveID{tls.X25519MLKEM768, tls.X25519},
			want:    tls.X25519MLKEM768,
		},
		{
			name:        "classical only",
			version:     tls.VersionTLS13,
			groups:      []tls.CurveID{tls.X25519},
			want:        tls.X25519,
			strictError: "remote error: tls: handshake failure",
		},
		{
			name:        "tls 1.2",
			version:     tls.VersionTLS12,
			groups:      []tls.CurveID{tls.X25519},
			want:        tls.X25519,
			strictError: "remote error: tls: protocol version not supported",
		},
	}
	if requirePQC {
		for _, group := range []tls.CurveID{tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024} {
			tests = append(tests, handshakeCase{
				name:    group.String(),
				version: tls.VersionTLS13,
				groups:  []tls.CurveID{group},
				want:    group,
			})
		}
	}

	protocols := []int{2}
	if enableHTTP3 {
		protocols = append(protocols, 3)
	}
	for _, protocol := range protocols {
		t.Run(fmt.Sprintf("http%d", protocol), func(t *testing.T) {
			for _, tt := range tests {
				if protocol == 3 && tt.version == tls.VersionTLS12 {
					continue
				}
				t.Run(tt.name, func(t *testing.T) {
					config := &tls.Config{
						RootCAs:          roots,
						MinVersion:       tt.version,
						MaxVersion:       tt.version,
						CurvePreferences: tt.groups,
					}
					resp, err := requestWithTLS(url, config, protocol)
					if requirePQC && tt.strictError != "" {
						require.Nil(t, resp)
						if protocol == 3 {
							var transportErr *quic.TransportError
							require.ErrorAs(t, err, &transportErr)
							// QUIC CRYPTO_ERROR encodes a TLS alert as 0x100 + alert.
							const handshakeFailure = quic.TransportErrorCode(0x100 + 40)
							require.Equal(t, handshakeFailure, transportErr.ErrorCode)
							require.True(t, transportErr.Remote)
						} else {
							require.ErrorContains(t, err, tt.strictError)
						}
						return
					}
					require.NoError(t, err)
					checkTLSResponse(t, resp, protocol, tt.version, tt.want)
				})
			}
		})
	}
}

func requestWithTLS(url string, config *tls.Config, protocol int) (*http.Response, error) {
	client := &http.Client{Timeout: time.Second}
	if protocol == 3 {
		transport := &http3.Transport{TLSClientConfig: config}
		defer transport.Close()
		client.Transport = transport
	} else {
		transport := &http.Transport{
			TLSClientConfig:   config,
			ForceAttemptHTTP2: true,
		}
		defer transport.CloseIdleConnections()
		client.Transport = transport
	}

	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	return resp, nil
}

func checkTLSResponse(t *testing.T, resp *http.Response, protocol int, version uint16, group tls.CurveID) {
	t.Helper()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, protocol, resp.ProtoMajor)
	require.NotNil(t, resp.TLS)
	require.True(t, resp.TLS.HandshakeComplete)
	require.NotEmpty(t, resp.TLS.VerifiedChains)
	require.False(t, resp.TLS.DidResume)
	require.Equal(t, version, resp.TLS.Version)
	require.Equal(t, group, resp.TLS.CurveID)
}

func waitForTLSService(t *testing.T, url string, fixture tlsFixture, withHTTP3 bool) {
	t.Helper()
	config := &tls.Config{
		RootCAs:          fixture.roots,
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}
	protocols := []int{2}
	if withHTTP3 {
		protocols = []int{3, 2}
	}
	for _, protocol := range protocols {
		var resp *http.Response
		require.Eventually(t, func() bool {
			var err error
			resp, err = requestWithTLS(url, config, protocol)
			return err == nil && resp.TLS != nil && len(resp.TLS.PeerCertificates) != 0 &&
				resp.TLS.PeerCertificates[0].Equal(fixture.leaf)
		}, 10*time.Second, 50*time.Millisecond, "waiting for HTTP/%d with the expected certificate", protocol)
		checkTLSResponse(t, resp, protocol, tls.VersionTLS13, tls.X25519MLKEM768)
		if protocol == 2 && withHTTP3 {
			_, port, err := net.SplitHostPort(resp.Request.URL.Host)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf(`h3=":%s"; ma=2592000`, port), resp.Header.Get("Alt-Svc"))
		}
		if !withHTTP3 {
			require.Empty(t, resp.Header.Get("Alt-Svc"))
		}
	}
}

func startTLSService(t *testing.T, binary string, fixture tlsFixture, flags []string) (string, *os.Process) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	args := append([]string{
		"-bind", "", "-tls-bind", addr, "-tls-crt", fixture.certPath, "-tls-key", fixture.keyPath,
	}, flags...)
	cmd := exec.Command(binary, args...)
	logFile, err := os.Create(filepath.Join(t.TempDir(), "server.log"))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, logFile.Close())
		if t.Failed() {
			logs, readErr := os.ReadFile(logFile.Name())
			require.NoError(t, readErr)
			t.Logf("service logs:\n%s", logs)
		}
	})
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			t.Error(killErr)
		}
		_ = cmd.Wait() // Reap the subprocess after killing it.
	})
	return "https://" + addr, cmd.Process
}

type tlsFixture struct {
	certPath string
	keyPath  string
	roots    *x509.CertPool
	leaf     *x509.Certificate
}

func newTLSFixture(t *testing.T) tlsFixture {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ca := &x509.Certificate{
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err = x509.ParseCertificate(caDER)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{
		NotBefore:   now.Add(-time.Hour),
		NotAfter:    now.Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	leaf, err = x509.ParseCertificate(leafDER)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	fixture := tlsFixture{
		certPath: filepath.Join(dir, "server.pem"),
		keyPath:  filepath.Join(dir, "server.key"),
		roots:    roots,
		leaf:     leaf,
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	require.NoError(t, os.WriteFile(fixture.certPath, certPEM, 0o600))
	require.NoError(t, os.WriteFile(fixture.keyPath, keyPEM, 0o600))
	return fixture
}
