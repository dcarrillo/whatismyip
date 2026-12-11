package server

import (
	"crypto/tls"
	"errors"
	"log"
	"net/http"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

func (t *TLS) newHTTP3Server(config *tls.Config) *http3.Server {
	srv := &http3.Server{
		Addr:      t.options.Address,
		Handler:   t.handler,
		TLSConfig: config,
	}
	if t.options.RequirePQC {
		srv.QUICConfig = &quic.Config{Allow0RTT: false}
	}
	return srv
}

func advertiseHTTP3(handler http.Handler, srv *http3.Server) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		// During startup or shutdown the HTTP/3 listener may not have a port to advertise.
		if err := srv.SetQUICHeaders(rw.Header()); err != nil && !errors.Is(err, http3.ErrNoAltSvcPort) {
			log.Printf("Failed to set QUIC headers: %s", err)
		}
		handler.ServeHTTP(rw, req)
	})
}
