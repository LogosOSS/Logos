package main

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCloudTransportNegotiatesHTTP11WithHTTP2Provider(t *testing.T) {
	t.Run("default", checkCloudTransportHTTP11)
	t.Run("http2client=0", func(t *testing.T) {
		t.Setenv("GODEBUG", "http2client=0")
		// Clone initializes the default transport once. Start this case with a fresh one.
		previous := http.DefaultTransport
		http.DefaultTransport = &http.Transport{ForceAttemptHTTP2: true}
		t.Cleanup(func() { http.DefaultTransport = previous })
		checkCloudTransportHTTP11(t)
	})
}

func checkCloudTransportHTTP11(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.1" || r.TLS.NegotiatedProtocol != "http/1.1" {
			t.Errorf("unexpected protocol: %s (%s)", r.Proto, r.TLS.NegotiatedProtocol)
		}
		io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	srv.StartTLS()
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := newTransport()
	if tr.TLSClientConfig == nil {
		t.Fatal("gateway transport did not initialize its TLS configuration")
	}
	tr.TLSClientConfig.RootCAs = pool
	defer tr.CloseIdleConnections()
	c := http.Client{Transport: tr}
	res, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || string(b) != "ok" {
		t.Fatal(string(b), err)
	}
}
