package server

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"

	"github.com/quic-go/quic-go/http3"
)

// TLSOptions configures the native HTTPS and optional HTTP/3 listeners.
type TLSOptions struct {
	Address     string
	CertPath    string
	KeyPath     string
	Timeouts    Timeouts
	EnableHTTP3 bool
	RequirePQC  bool
}

type TLS struct {
	server    *http.Server
	http3     *http3.Server
	http3Conn net.PacketConn
	handler   http.Handler
	ctx       context.Context
	options   TLSOptions
	serving   sync.WaitGroup
}

// NewTLSServer creates an HTTPS server and optionally an HTTP/3 server.
func NewTLSServer(ctx context.Context, handler http.Handler, options TLSOptions) *TLS {
	return &TLS{
		handler: handler,
		ctx:     ctx,
		options: options,
	}
}

func (t *TLS) Start() {
	cert, err := tls.LoadX509KeyPair(t.options.CertPath, t.options.KeyPath)
	if err != nil {
		log.Fatalf("Failed to load TLS certificate: %v", err)
	}

	t.server = &http.Server{
		Addr:         t.options.Address,
		Handler:      t.handler,
		ReadTimeout:  t.options.Timeouts.ReadTimeout,
		WriteTimeout: t.options.Timeouts.WriteTimeout,
		TLSConfig:    t.tlsConfig(cert, tls.VersionTLS12),
	}

	if t.options.EnableHTTP3 {
		conn, err := net.ListenPacket("udp", t.options.Address)
		if err != nil {
			log.Fatalf("Failed to bind QUIC listener: %v", err)
		}
		t.http3Conn = conn
		t.http3 = t.newHTTP3Server(t.tlsConfig(cert, tls.VersionTLS13))
		t.server.Handler = advertiseHTTP3(t.handler, t.http3)
		log.Printf("Starting QUIC server listening on %s (udp)", t.options.Address)
		t.serving.Go(func() {
			if err := t.http3.Serve(conn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("QUIC server: %v", err)
			}
		})
	}

	log.Printf("Starting TLS server listening on %s", t.options.Address)
	t.serving.Go(func() {
		if err := t.server.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("TLS server: %v", err)
		}
	})
}

func (t *TLS) Stop() {
	log.Print("Stopping TLS server...")
	ctx, cancel := context.WithTimeout(t.ctx, shutdownTimeout)
	if err := t.server.Shutdown(ctx); err != nil {
		log.Printf("TLS server forced to shutdown: %s", err)
	}
	cancel()

	if t.http3 != nil {
		log.Print("Stopping QUIC server...")
		ctx, cancel := context.WithTimeout(t.ctx, shutdownTimeout)
		defer cancel()
		if err := t.http3.Shutdown(ctx); err != nil {
			log.Printf("QUIC server forced to shutdown: %s", err)
		}
		// Release the UDP port before a reload starts a new HTTP/3 server.
		if err := t.http3Conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Printf("Failed to close QUIC socket: %v", err)
		}
	}
	t.serving.Wait()
}

func (t *TLS) tlsConfig(cert tls.Certificate, minVersion uint16) *tls.Config {
	config := &tls.Config{
		MinVersion:   minVersion,
		Certificates: []tls.Certificate{cert},
	}
	if t.options.RequirePQC {
		config.MinVersion = tls.VersionTLS13
		config.CurvePreferences = []tls.CurveID{
			tls.X25519MLKEM768,
			tls.SecP256r1MLKEM768,
			tls.SecP384r1MLKEM1024,
		}
	}
	return config
}
