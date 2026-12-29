package runtime

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cca2878/crawlbox/internal/config"
	"github.com/cca2878/crawlbox/internal/wire"
)

// Only DNS routing is replaced in this fixture. The transport verifies the
// actual URL hostname and certificate chain at each HTTPS server.
func TestHTTPSVerificationAtEveryHop(t *testing.T) {
	now := time.Now()
	key := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	rootKey := key()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-48 * time.Hour), NotAfter: now.Add(48 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	names := []string{"origin.example", "relay.example", "last.example"}
	site := func(t *testing.T, i int, kind string, handler http.HandlerFunc) string {
		t.Helper()
		k := key()
		cert := &x509.Certificate{SerialNumber: big.NewInt(int64(2 + i)), DNSNames: []string{names[i]}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		issuer, signer := root, rootKey
		switch kind {
		case "untrusted":
			signer = key()
			issuer = ca
		case "self-signed":
			signer = k
			issuer = cert
		case "expired":
			cert.NotBefore = now.Add(-24 * time.Hour)
			cert.NotAfter = now.Add(-time.Hour)
		case "future":
			cert.NotBefore = now.Add(30 * time.Minute)
		case "wrong name":
			cert.DNSNames = []string{"other.example"}
		case "wrong use":
			cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		b, err := x509.CreateCertificate(rand.Reader, cert, issuer, &k.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(handler)
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{b}, PrivateKey: k}}}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv.Listener.Addr().String()
	}
	for _, kind := range []string{"valid", "untrusted", "self-signed", "expired", "future", "wrong name", "wrong use", "unlisted relay", "bad relay"} {
		t.Run(kind, func(t *testing.T) {
			var finalHits atomic.Int32
			addresses := make(map[string]string)
			for i, host := range names {
				cert := "valid"
				if kind == "bad relay" {
					if i == 1 {
						cert = "expired"
					}
				} else if i == 2 {
					cert = kind
				}
				addresses[host+":443"] = site(t, i, cert, func(w http.ResponseWriter, r *http.Request) {
					if i == 2 {
						finalHits.Add(1)
						w.Write([]byte("ok"))
						return
					}
					http.Redirect(w, r, "https://"+names[i+1]+r.URL.Path, 302)
				})
			}
			entries := names
			rules := wire.Redirects{{From: names[0], To: names[2]}, {From: names[1], To: names[2]}}
			if kind == "unlisted relay" || kind == "bad relay" {
				entries = names[:1]
				rules = rules[:1]
			}
			h := policyHost(t, config.Source{Hosts: entries, Redirects: rules}, wire.Descriptor{ABI: wire.ABI2, Hosts: entries, Redirects: rules})
			if h.transport.TLSClientConfig == nil {
				h.transport.TLSClientConfig = &tls.Config{}
			}
			if h.transport.TLSClientConfig.InsecureSkipVerify {
				t.Fatal("TLS verification is disabled")
			}
			h.transport.TLSClientConfig.RootCAs = roots
			h.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, addresses[addr])
			}
			// A direct call, a single redirect and a chain with an intermediate
			// that is not covered by the origin's destination rule.
			for _, host := range entries {
				r, err := h.Call(t.Context(), wire.Request{Op: "http", URL: "https://" + host + "/file"})
				if kind == "valid" || kind == "unlisted relay" {
					if err != nil || r.Status != 200 || r.Size != 2 {
						t.Fatalf("trusted endpoint %s: %+v %v", host, r, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "TLS certificate") || r.Handle != "" || finalHits.Load() != 0 || len(h.objects) != 0 {
					t.Fatalf("rejected endpoint %s: %+v %v", host, r, err)
				}
			}
		})
	}
}
