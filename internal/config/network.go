package config

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/cca2878/crawlbox/internal/wire"
	"github.com/gobwas/glob"
)

// Network is an immutable policy for one side of the host/plugin boundary.
// A nil rules slice falls back to checking each destination against hosts.
// An explicitly empty list allows no redirects.
type Network struct {
	hosts  []hostPattern
	rules  []redirectPair
	legacy []glob.Glob
}

type redirectPair struct{ from, to hostPattern }

type hostPattern struct {
	literal string
	suffix  string
	re      *regexp.Regexp
}

var dnsLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func dnsName(s string) bool {
	if len(s) > 253 || net.ParseIP(s) != nil {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func parsePattern(s string, wildcard bool) (hostPattern, error) {
	// Keep the old literal host "re" with an explicit numerical port.
	if raw, ok := strings.CutPrefix(s, "re:"); ok {
		if _, err := strconv.ParseUint(raw, 10, 16); err != nil {
			if _, err := regexp.Compile(raw); err != nil {
				return hostPattern{}, fmt.Errorf("invalid host regexp: %w", err)
			}
			re, err := regexp.Compile(`(?i)\A(?:` + raw + `)\z`)
			if err != nil || re.MatchString("") {
				return hostPattern{}, fmt.Errorf("invalid or empty-matching host regexp")
			}
			return hostPattern{re: re}, nil
		}
	}
	if suffix, ok := strings.CutPrefix(s, "*."); ok && wildcard && strings.Contains(suffix, ".") && dnsName(suffix) {
		return hostPattern{suffix: suffix}, nil
	}
	if s == "" || strings.ContainsAny(s, "/*?#@ \t\r\n\\") {
		return hostPattern{}, fmt.Errorf("expected a host or host:port")
	}
	u, err := url.Parse("https://" + s)
	if err != nil || u.Hostname() == "" || u.Host != s || strings.HasSuffix(s, ":") {
		return hostPattern{}, fmt.Errorf("invalid host or port")
	}
	if port := u.Port(); port != "" {
		if v, err := strconv.ParseUint(port, 10, 16); err != nil || v == 0 {
			return hostPattern{}, fmt.Errorf("invalid port")
		}
	}
	return hostPattern{literal: s}, nil
}

func (p hostPattern) matches(host string) bool {
	if p.literal != "" {
		return strings.EqualFold(p.literal, host)
	}
	if !dnsName(host) {
		return false
	}
	if p.re != nil {
		return p.re.MatchString(host)
	}
	_, base, ok := strings.Cut(host, ".")
	return ok && strings.EqualFold(p.suffix, base)
}

func compileNetwork(hosts []string, redirects wire.Redirects) (*Network, error) {
	n := &Network{}
	for i, raw := range hosts {
		p, err := parsePattern(raw, false)
		if err != nil {
			return nil, fmt.Errorf("hosts[%d]: %w", i, err)
		}
		n.hosts = append(n.hosts, p)
	}
	if redirects != nil {
		n.rules = make([]redirectPair, len(redirects))
	}
	for i, r := range redirects {
		from, err := parsePattern(r.From, true)
		if err != nil {
			return nil, fmt.Errorf("redirects[%d].from: %w", i, err)
		}
		to, err := parsePattern(r.To, true)
		if err != nil {
			return nil, fmt.Errorf("redirects[%d].to: %w", i, err)
		}
		n.rules[i] = redirectPair{from, to}
	}
	return n, nil
}

// SourceNetwork returns the policy prepared by Validate. Embedded callers
// constructing a source directly use the same validation.
func (s Source) SourceNetwork() (*Network, error) {
	if s.network != nil {
		return s.network, nil
	}
	return compileNetwork(s.Hosts, s.Redirects)
}

func PluginNetwork(d wire.Descriptor) (*Network, error) {
	if !d.Supported() {
		return nil, fmt.Errorf("unsupported plugin ABI %d or incompatible redirect declaration", d.ABI)
	}
	if d.ABI == wire.ABI2 {
		return compileNetwork(d.Hosts, d.Redirects)
	}
	// ABI 1 patterns continue to match one DNS label and can omit the port.
	n := &Network{}
	for _, v := range d.Hosts {
		if g, err := glob.Compile(v, '.'); err == nil {
			n.legacy = append(n.legacy, g)
		}
	}
	return n, nil
}

func (n *Network) AllowsHost(u *url.URL) bool {
	for _, p := range n.hosts {
		if p.matches(u.Host) {
			return true
		}
	}
	for _, g := range n.legacy {
		if g.Match(u.Host) || g.Match(u.Hostname()) {
			return true
		}
	}
	return false
}

func (n *Network) Explicit() bool { return n.rules != nil }

func (n *Network) AllowsFrom(origin string) bool {
	for _, r := range n.rules {
		if r.from.matches(origin) {
			return true
		}
	}
	return false
}

func (n *Network) AllowsRedirect(from string, to *url.URL) bool {
	if n.rules == nil {
		return n.AllowsHost(to)
	}
	for _, r := range n.rules {
		if r.from.matches(from) && r.to.matches(to.Host) {
			return true
		}
	}
	return false
}
