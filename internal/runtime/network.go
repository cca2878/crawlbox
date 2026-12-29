package runtime

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/cca2878/crawlbox/internal/config"
	"github.com/cca2878/crawlbox/internal/wire"
)

type networkAccess struct {
	source, plugin *config.Network
}

func prepareNetwork(s config.Source, d wire.Descriptor) (networkAccess, error) {
	source, err := s.SourceNetwork()
	if err != nil {
		return networkAccess{}, fmt.Errorf("source %s: %w", s.ID, err)
	}
	plugin, err := config.PluginNetwork(d)
	if err != nil {
		return networkAccess{}, fmt.Errorf("plugin %s: %w", d.ID, err)
	}
	return networkAccess{source: source, plugin: plugin}, nil
}

var (
	errRedirectDenied = errors.New("redirect not authorized")
	errDowngrade      = errors.New("HTTPS downgrade refused")
	errRedirectLimit  = errors.New("redirect limit")
	errNonPublic      = errors.New("non-public network target denied")
)

func validTarget(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && u.Opaque == "" && u.Hostname() != "" && !strings.HasSuffix(u.Host, ":")
}

func publicHTTPS(u *url.URL) bool {
	return u.Scheme == "https" && (u.Port() == "" || u.Port() == "443")
}

// A query may itself contain credentials. Treat ambiguous initial requests
// conservatively. A signed Location supplied later by a server is kept intact.
func publicRead(req *http.Request) bool {
	if !publicHTTPS(req.URL) || req.URL.RawQuery != "" || (req.Method != http.MethodGet && req.Method != http.MethodHead) ||
		req.Body != nil && req.Body != http.NoBody {
		return false
	}
	for name := range req.Header {
		switch name {
		case "Accept", "User-Agent", "Range":
		default:
			return false
		}
	}
	return true
}

func (n networkAccess) allowsPair(from string, to *url.URL) bool {
	return n.source.AllowsRedirect(from, to) && n.plugin.AllowsRedirect(from, to)
}

// fetch makes a fresh policy decision per operation. Only the transport
// (connections and their dial-time address checks) is shared across requests.
func (h *Host) fetch(req *http.Request) (*http.Response, error) {
	n := h.network
	if !validTarget(req.URL) || !n.source.AllowsHost(req.URL) || !n.plugin.AllowsHost(req.URL) {
		return nil, errors.New("network target not authorized")
	}
	origin := req.URL.Host
	endpoints := !h.Source.AllowPrivateTargets && n.source.Explicit() && n.plugin.Explicit() && publicRead(req)
	redirected, crossed := false, false
	c := http.Client{Transport: h.transport, Timeout: 10 * time.Minute}
	c.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errRedirectLimit
		}
		prev := via[len(via)-1]
		if !validTarget(next.URL) {
			return errRedirectDenied
		}
		if prev.URL.Scheme == "https" && next.URL.Scheme != "https" {
			return errDowngrade
		}
		if endpoints {
			if !publicHTTPS(next.URL) || !n.source.AllowsFrom(origin) || !n.plugin.AllowsFrom(origin) {
				return errRedirectDenied
			}
		} else if !n.allowsPair(prev.URL.Host, next.URL) {
			return errRedirectDenied
		}
		redirected = true
		// net/http can restore headers from the first request on later hops.
		// Never restore credentials after leaving the original origin.
		crossed = crossed || prev.URL.Scheme != next.URL.Scheme || !strings.EqualFold(prev.URL.Host, next.URL.Host)
		if endpoints || crossed {
			next.Header = make(http.Header)
			keys := []string{"Accept", "User-Agent", "Range"}
			if next.Body != nil && next.Body != http.NoBody {
				keys = append(keys, "Content-Type", "Content-Encoding")
			}
			for _, k := range keys {
				if v := prev.Header.Get(k); v != "" {
					next.Header.Set(k, v)
				}
			}
		}
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		// url.Error can contain a signed Location. Only expose stable categories.
		for _, cause := range []error{errRedirectDenied, errDowngrade, errRedirectLimit, errNonPublic, context.Canceled, context.DeadlineExceeded} {
			if errors.Is(err, cause) {
				return nil, cause
			}
		}
		var cert *tls.CertificateVerificationError
		if errors.As(err, &cert) {
			return nil, errors.New("upstream TLS certificate verification failed")
		}
		return nil, errors.New("upstream request failed")
	}
	// Check every terminal status before the caller can stage or inspect it.
	if endpoints && redirected && !n.allowsPair(origin, resp.Request.URL) {
		resp.Body.Close()
		return nil, errors.New("redirect destination not authorized")
	}
	return resp, nil
}

// IsGlobalUnicast alone includes private, shared, documentation and reserved
// space. Exclude special-use prefixes as well, including IPv6 transition
// mechanisms. See the IANA IPv4 and IPv6 special-purpose address registries.
var specialUse = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}
var globalV6 = netip.MustParsePrefix("2000::/3")

func publicAddress(addr netip.Addr) bool {
	if addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Is6() && !globalV6.Contains(addr) {
		return false
	}
	for _, prefix := range specialUse {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func upstreamTransport(allowPrivate bool) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if !allowPrivate {
			for _, ip := range ips {
				if !publicAddress(ip) {
					return nil, errNonPublic
				}
			}
		}
		// Dial only checked addresses. Transport still verifies TLS against the
		// URL hostname, including after redirection.
		dialer := net.Dialer{Timeout: 30 * time.Second}
		var last error = errors.New("no upstream address")
		for _, ip := range ips {
			c, e := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if e == nil {
				return c, nil
			}
			last = e
		}
		return nil, last
	}
	return tr
}
