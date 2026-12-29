package runtime

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/cca2878/crawlbox/internal/config"
	"github.com/cca2878/crawlbox/internal/wire"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func responseFor(r *http.Request, status int, location string) *http.Response {
	resp := &http.Response{Request: r, StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data"))}
	if location != "" {
		resp.Header.Set("Location", location)
	}
	return resp
}

func policyHost(t *testing.T, s config.Source, d wire.Descriptor) *Host {
	t.Helper()
	s.StagingBytes = 1 << 20
	s.DownloadParallel = 1
	h := newTestHost(t, s, d, t.TempDir(), Previous{}, nil)
	// These tests register an in-process HTTPS transport. Disable automatic
	// HTTP/2 registration for the same scheme in the fixture only.
	h.transport.Protocols = new(http.Protocols)
	h.transport.Protocols.SetHTTP1(true)
	t.Cleanup(h.Close)
	return h
}

// Public GET and HEAD can transit an unlisted node, but neither the body
// nor the status of an unapproved final response can reach the plugin.
func TestRedirectEndpoints(t *testing.T) {
	const a = "origin.example"
	const b = "relay.example"
	const z = "node.cdn.example"
	const final = "https://" + z + "/file?opaque=true"
	pair := func(from, to string) wire.Redirects { return wire.Redirects{{From: from, To: to}} }
	for _, tc := range []struct {
		name  string
		calls int
		ok    bool
	}{
		{"get", 3, true}, {"head", 3, true}, {"range", 3, true}, {"direct entry", 1, true},
		{"direct relay", 0, false}, {"direct cdn", 0, false},
		{"source denies origin", 0, false}, {"plugin denies origin", 0, false},
		{"source denies final", 3, false}, {"plugin denies final", 3, false}, {"mismatched pairs", 3, false},
		{"final error", 3, false}, {"terminal 302", 3, false}, {"relay stops", 2, false},
		{"missing from", 1, false}, {"no plugin redirects", 1, false}, {"no source redirects", 1, false},
		{"disabled", 1, false}, {"plugin disabled", 1, false}, {"legacy plugin", 1, false},
		{"downgrade", 1, false}, {"bad port", 1, false}, {"credentials in location", 1, false},
		{"post becomes get", 1, false}, {"private targets", 1, false}, {"body", 1, false},
		{"cookie", 1, false}, {"authorization", 1, false}, {"custom", 1, false}, {"query", 1, false},
		{"loop", 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := config.Source{Hosts: []string{a}, Redirects: pair(a, "*.cdn.example")}
			d := wire.Descriptor{ABI: wire.ABI2, Hosts: []string{a}, Redirects: pair(`re:origin\.example`, z)}
			q := wire.Request{Op: "http", URL: "https://" + a + "/file", Headers: map[string]string{"User-Agent": "test", "Accept": "*/*"}}
			switch tc.name {
			case "head":
				q.Method = "HEAD"
			case "range":
				q.Headers["Range"] = "bytes=-4"
			case "direct relay":
				q.URL = "https://" + b
			case "direct cdn":
				q.URL = final
			case "source denies origin":
				s.Hosts = nil
			case "plugin denies origin":
				d.Hosts = nil
			case "source denies final":
				s.Redirects = pair(a, "other.example")
			case "plugin denies final":
				d.Redirects = pair(a, "other.example")
			case "mismatched pairs":
				s.Redirects = append(pair(a, "other.example"), wire.Redirect{From: b, To: z})
			case "missing from":
				d.Redirects = pair(b, z)
			case "no plugin redirects":
				d.Redirects = nil
			case "no source redirects":
				s.Redirects = nil
			case "disabled":
				s.Redirects = wire.Redirects{}
			case "plugin disabled":
				d.Redirects = wire.Redirects{}
			case "legacy plugin":
				d.ABI = wire.ABI
				d.Redirects = nil
			case "post becomes get":
				q.Method = "POST"
			case "private targets":
				s.AllowPrivateTargets = true
			case "body":
				q.Body = []byte("private")
			case "cookie":
				q.Headers["Cookie"] = "private"
			case "authorization":
				q.Headers["Authorization"] = "private"
			case "custom":
				q.Headers["X-Api-Key"] = "private"
			case "query":
				q.URL += "?token=private"
			}
			h := policyHost(t, s, d)
			calls := 0
			h.transport.RegisterProtocol("https", testTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					if r.Header.Get("Referer") != "" || r.Header.Get("User-Agent") != "test" || r.Header.Get("Range") != q.Headers["Range"] {
						t.Errorf("incorrect redirect headers: %v", r.Header)
					}
				}
				if calls == 1 {
					target := "https://" + b + "/transit"
					switch tc.name {
					case "direct entry":
						return responseFor(r, 200, ""), nil
					case "downgrade":
						target = "http://" + b
					case "bad port":
						target = "https://" + b + ":9443"
					case "credentials in location":
						target = "https://secret@" + b
					}
					return responseFor(r, 302, target), nil
				}
				if tc.name == "loop" {
					return responseFor(r, 302, "/repeat"), nil
				}
				if calls == 2 {
					if tc.name == "relay stops" {
						return responseFor(r, 200, ""), nil
					}
					if tc.name == "final error" {
						return responseFor(r, 302, "https://unapproved.example/?token=hidden"), nil
					}
					if tc.name == "terminal 302" {
						return responseFor(r, 302, "https://unapproved.example/"), nil
					}
					return responseFor(r, 307, final), nil
				}
				switch tc.name {
				case "final error":
					return responseFor(r, 404, ""), nil
				case "terminal 302":
					return responseFor(r, 302, ""), nil
				}
				if r.URL.String() != final {
					t.Fatalf("modified destination %s", r.URL)
				}
				if tc.name == "range" {
					resp := responseFor(r, 206, "")
					resp.Header.Set("Content-Range", "bytes 8-11/12")
					return resp, nil
				}
				return responseFor(r, 200, ""), nil
			}))
			r, err := h.Call(t.Context(), q)
			if (err == nil) != tc.ok || calls != tc.calls {
				t.Fatalf("calls=%d res=%+v err=%v", calls, r, err)
			}
			if tc.ok {
				if r.Handle == "" || tc.name == "range" && r.Headers["Content-Range"] != "bytes 8-11/12" {
					t.Fatal("missing response")
				}
			} else {
				files, e := os.ReadDir(h.Dir)
				if e != nil || len(files) != 0 || h.used != 0 || r.Status != 0 || r.Headers != nil || r.Handle != "" || strings.Contains(err.Error(), "hidden") {
					t.Fatalf("leaked response or staged bytes: %+v %v", r, err)
				}
			}
		})
	}
}

func TestStrictRedirects(t *testing.T) {
	const a, b, z = "api.example", "middle.example", "last.example"
	rules := wire.Redirects{{From: a, To: b}, {From: b, To: z}}
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, deny := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/deny=%t", status, deny), func(t *testing.T) {
				s := config.Source{Hosts: []string{a}, Redirects: rules}
				d := wire.Descriptor{ABI: wire.ABI2, Hosts: []string{a}, Redirects: rules}
				if deny {
					d.Redirects = wire.Redirects{{From: a, To: b}, {From: a, To: z}}
				}
				h := policyHost(t, s, d)
				calls := 0
				h.transport.RegisterProtocol("https", testTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						return responseFor(r, status, "https://"+b), nil
					}
					if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" || r.Header.Get("X-Token") != "" {
						t.Fatal("forwarded credentials")
					}
					if status == 307 || status == 308 {
						body, e := io.ReadAll(r.Body)
						if e != nil || !bytes.Equal(body, []byte("fixture")) || r.Method != "POST" || r.Header.Get("Content-Type") != "text/plain" {
							t.Fatalf("lost method or body: %q %v", body, e)
						}
					} else if r.Method != "GET" || r.Body != nil && r.Body != http.NoBody {
						t.Fatal("unexpected redirect method")
					}
					if calls == 2 {
						return responseFor(r, status, "https://"+z), nil
					}
					return responseFor(r, 200, ""), nil
				}))
				_, err := h.Call(t.Context(), wire.Request{Op: "http", URL: "https://" + a, Method: "POST", Body: []byte("fixture"), Headers: map[string]string{"Cookie": "unused", "Authorization": "unused", "X-Token": "unused", "Content-Type": "text/plain"}})
				if deny && (!errors.Is(err, errRedirectDenied) || calls != 2) || !deny && (err != nil || calls != 3) {
					t.Fatalf("calls=%d error=%v", calls, err)
				}
			})
		}
	}
}

func TestPublicAddresses(t *testing.T) {
	for _, ip := range []string{"0.0.0.1", "127.0.0.1", "10.1.2.3", "172.31.0.1", "192.168.10.1", "169.254.169.254", "100.64.0.1", "192.0.2.1", "198.19.1.1", "203.0.113.1", "224.0.0.1", "240.0.0.1", "::", "::1", "::ffff:127.0.0.1", "::ffff:100.65.1.1", "fc00::1", "fe80::2%eth0", "ff02::1", "2001:db8::1", "2002:7f00:1::1", "64:ff9b::7f00:1", "3fff::1"} {
		if publicAddress(netip.MustParseAddr(ip)) {
			t.Errorf("accepted %s", ip)
		}
	}
	for _, ip := range []string{"1.1.1.1", "::ffff:8.8.8.8", "2606:4700:4700::1111"} {
		if !publicAddress(netip.MustParseAddr(ip)) {
			t.Errorf("denied %s", ip)
		}
	}
}

func TestMissingRedirectPolicyFallsBackPerSide(t *testing.T) {
	const from, to = "a.example", "b.example"
	edge := wire.Redirects{{From: from, To: to}}
	both := []string{from, to}
	origin := both[:1]
	for _, tc := range []struct {
		name           string
		hosts          []string
		source, plugin wire.Redirects
		declared       []string
		abi            int
		ok             bool
	}{
		{"v1 literal and legacy glob", both, nil, nil, []string{"*.example"}, wire.ABI, true},
		{"v1 cannot transit unlisted host", origin, nil, nil, both, wire.ABI, false},
		{"v1 source grants one edge", origin, edge, nil, both, wire.ABI, true},
		{"v1 plugin refuses edge", both, edge, nil, origin, wire.ABI, false},
		{"v2 implicit source", both, nil, edge, origin, wire.ABI2, true},
		{"v2 implicit descriptor", origin, edge, nil, both, wire.ABI2, true},
		{"v2 both omitted", both, nil, nil, both, wire.ABI2, true},
		{"explicit empty source", both, wire.Redirects{}, edge, both, wire.ABI2, false},
		{"explicit empty descriptor", both, edge, wire.Redirects{}, both, wire.ABI2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := policyHost(t, config.Source{Hosts: tc.hosts, Redirects: tc.source}, wire.Descriptor{ABI: tc.abi, Hosts: tc.declared, Redirects: tc.plugin})
			hits := 0
			h.transport.RegisterProtocol("https", testTransport(func(r *http.Request) (*http.Response, error) {
				hits++
				if hits == 1 {
					return responseFor(r, 302, "https://"+to+"/"), nil
				}
				return responseFor(r, 200, ""), nil
			}))
			_, err := h.Call(t.Context(), wire.Request{Op: "http", URL: "https://" + from + "/"})
			if (err == nil) != tc.ok || (hits == 2) != tc.ok {
				t.Fatalf("%d requests, error %v", hits, err)
			}
		})
	}
}
