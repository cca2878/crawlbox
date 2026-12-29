package config

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cca2878/crawlbox/internal/wire"
	"go.yaml.in/yaml/v3"
)

func loadNetworkSource(t *testing.T, fields string) (Source, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "source.yaml")
	data := "credentials: unused\nkopia_config: unused\nsources:\n  - id: fixture\n    plugin: example.wasm\n    sha256: '" + strings.Repeat("0", 64) + "'\n    " + strings.ReplaceAll(fields, "\n", "\n    ") + "\n"
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(file)
	if err != nil {
		return Source{}, err
	}
	return cfg.Sources[0], nil
}

func TestNetworkRuleLanguage(t *testing.T) {
	const fields = `hosts: ['re:files\.example|mirror\.example', 'local.example:8443', '[::1]:9443', '127.0.0.1']
redirects:
  - from: 're:(?:files|mirror)\.example'
    to: '*.cdn.example'
  - from: '*.cdn.example'
    to: 're:node[0-9]+\.storage\.example'`
	s, err := loadNetworkSource(t, fields)
	if err != nil {
		t.Fatal(err)
	}
	plugin, err := PluginNetwork(wire.Descriptor{ABI: wire.ABI2, Hosts: s.Hosts, Redirects: s.Redirects})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []*Network{s.network, plugin} {
		for _, tc := range []struct {
			host string
			ok   bool
		}{
			{"FILES.example", true}, {"mirror.example", true}, {"local.example:8443", true},
			{"local.example", false}, {"files.example.invalid", false}, {"xmirror.example", false},
			{"node.cdn.example", false}, {"files.example:8080", false}, {"[::1]:9443", true},
			{"[::1]", false}, {"127.0.0.1", true},
		} {
			if n.AllowsHost(&url.URL{Host: tc.host}) != tc.ok {
				t.Errorf("host %+v", tc)
			}
		}
		for _, tc := range []struct {
			from, to string
			ok       bool
		}{
			{"files.example", "A.cdn.example", true}, {"mirror.example", "cdn.example", false},
			{"files.example", "a.b.cdn.example", false}, {"files.example", "a.cdn.example:123", false},
			{"files.example", "a.cdn.example.attacker", false}, {"files.example", "a.cdn.example.", false},
			{"files.example", "node12.storage.example", false}, {"a.cdn.example", "node12.storage.example", true},
			{"bad.example", "a.cdn.example", false}, {"files.example", "files.example", false},
		} {
			if n.AllowsRedirect(tc.from, &url.URL{Host: tc.to}) != tc.ok {
				t.Errorf("redirect %+v", tc)
			}
		}
	}
}

func TestNetworkRuleValidation(t *testing.T) {
	for _, raw := range []string{
		"hosts: ['*.example.com']", "hosts: ['re:.*']", "hosts: ['re:[']", "hosts: ['https://files.example']",
		"hosts: ['files.example:bad']", "hosts: ['re:']", "redirects: null", "redirects:", "redirects: [null]",
		"redirects: [{from: x.example}]", "redirects: [{to: '*.cdn.example'}]",
		"redirects: [{from: x.example, to: '*.*.abc'}]", "redirects: [{from: x.example, to: 're:('}]",
		"redirects: [{from: x.example, to: a.example, extra: true}]", "redirects: [{from: x.example, to: '*'}]",
	} {
		if _, err := loadNetworkSource(t, raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, d := range []wire.Descriptor{
		{ABI: 3}, {ABI: wire.ABI, Redirects: wire.Redirects{}}, {ABI: wire.ABI2, Hosts: []string{"*.example.com"}},
		{ABI: wire.ABI2, Redirects: wire.Redirects{{From: "a", To: "re:("}}},
	} {
		if _, err := PluginNetwork(d); err == nil {
			t.Errorf("accepted %+v", d)
		}
	}
}

func TestNetworkAbsentAndEmptyRules(t *testing.T) {
	for _, tc := range []struct {
		rules             string
		explicit, allowed bool
	}{
		{"", false, true}, {"\nredirects: []", true, false}, {"\nredirects: [{from: a.example, to: a.example}]", true, true},
	} {
		s, err := loadNetworkSource(t, "hosts: [a.example]"+tc.rules)
		if err != nil {
			t.Fatal(err)
		}
		if s.network.Explicit() != tc.explicit || s.network.AllowsRedirect("a.example", &url.URL{Host: "a.example"}) != tc.allowed {
			t.Errorf("rules %+v", tc)
		}
		b, err := yaml.Marshal(s)
		if err != nil || strings.Contains(string(b), "redirects:") != tc.explicit {
			t.Errorf("lost rule presence: %v %s", err, b)
		}
	}
	n, err := PluginNetwork(wire.Descriptor{ABI: wire.ABI, Hosts: []string{"*.example.com", "127.0.0.1"}})
	if err != nil || n.Explicit() || !n.AllowsHost(&url.URL{Host: "a.example.com:8443"}) || n.AllowsHost(&url.URL{Host: "a.b.example.com"}) || !n.AllowsRedirect("x", &url.URL{Host: "127.0.0.1:9000"}) {
		t.Fatal("legacy descriptor semantics changed", err)
	}
}
