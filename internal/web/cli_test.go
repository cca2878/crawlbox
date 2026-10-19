package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cca2878/crawlbox/internal/app"
	"github.com/cca2878/crawlbox/internal/catalog"
	"github.com/cca2878/crawlbox/internal/config"
	"github.com/cca2878/crawlbox/internal/model"
	rt "github.com/cca2878/crawlbox/internal/runtime"
	"github.com/cca2878/crawlbox/internal/wire"
)

// Exercise the standalone client against the real handler and JSON models so
// API changes cannot silently leave the example script behind.
func TestPythonCLI(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for CLI contract test")
	}
	data := t.TempDir()
	store, err := catalog.Open(filepath.Join(data, "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Register(t.Context(), map[string]string{"alpha": "fixture", "hidden": "fixture"}); err != nil {
		t.Fatal(err)
	}
	content := []byte("fixture file bytes")
	entries := []wire.Entry{}
	for i := range 1001 {
		entries = append(entries, wire.Entry{Path: fmt.Sprintf("nested/file-%04d", i), Size: int64(len(content)), SHA256: rt.Sum(content)})
	}
	for _, name := range []string{"nested/space name.txt", "nested/中文.txt", "nested/100%.txt", "nested/a?b#c.txt", "nested/literal%20.txt", "nested/a+b:@&=$;.txt", "nested/literal%20+.txt"} {
		entries = append(entries, wire.Entry{Path: name, Size: int64(len(content)), SHA256: rt.Sum(content)})
	}
	parent := ""
	created := time.Now().UTC()
	var revision model.Revision
	for i := range 1001 {
		revision = model.Revision{ID: fmt.Sprintf("revision-%04d", i), Source: "alpha", Parent: parent, CreatedAt: created.Add(time.Duration(i) * time.Second), Plugin: wire.Descriptor{ID: "fixture", Version: "1"}, Metadata: json.RawMessage(`{"value":1}`)}
		if i == 0 || i == 1000 {
			revision.Tags = []string{"repeat"}
		}
		if i == 1000 {
			revision.Files, revision.Artifacts = entries, entries
			revision.Changes = []model.Change{{Path: entries[0].Path, Kind: "added", After: entries[0].SHA256}}
		}
		if err := store.Commit(t.Context(), revision); err != nil {
			t.Fatal(err)
		}
		parent = revision.ID
	}
	// Warm byte/archive caches let this offline contract test avoid Kopia.
	root := filepath.Join(data, "cache", revision.ID)
	for _, kind := range []string{"files", "artifacts"} {
		for _, entry := range append(entries[:1:1], entries[1001:]...) {
			path := filepath.Join(root, kind, filepath.FromSlash(entry.Path))
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, content, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "files/fixture", Mode: 0600, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "archive.tar.gz"), archive.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	_, token, err := store.CreateToken(t.Context(), "reader", []string{"alpha"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer((&Server{App: &app.App{Store: store, Config: config.Config{DataDir: data, CacheBytes: 1 << 30}}}).Handler())
	defer server.Close()
	script, err := filepath.Abs("../../scripts/crawlbox.py")
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) ([]byte, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), python, append([]string{script, "--base-url", server.URL + "/api/v1/", "--token", token, "--timeout", "10"}, args...)...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if err != nil {
			return stderr.Bytes(), err
		}
		return stdout.Bytes(), nil
	}
	for _, tc := range []struct {
		command string
		count   int
	}{{"sources", 1}, {"revisions", 1001}, {"tags", 2}, {"files", len(entries)}, {"artifacts", len(entries)}} {
		t.Run(tc.command, func(t *testing.T) {
			args := []string{tc.command}
			if tc.command != "sources" {
				args = append(args, "alpha")
			}
			out, err := run(args...)
			if err != nil {
				t.Fatalf("CLI: %v: %s", err, out)
			}
			var list []map[string]any
			if err := json.Unmarshal(out, &list); err != nil || len(list) != tc.count {
				t.Fatalf("listing count %d, want %d: %v", len(list), tc.count, err)
			}
		})
	}
	for _, command := range []string{"info", "changes"} {
		t.Run(command, func(t *testing.T) {
			out, err := run(command, "alpha", "-r", revision.ID)
			if err != nil {
				t.Fatalf("CLI: %v: %s", err, out)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if command == "info" && (got["id"] != revision.ID || got["state"] != nil || got["snapshot"] != nil) {
				t.Fatalf("public metadata: %v", got)
			}
			if command == "changes" && (len(got["files"].([]any)) != 1 || got["artifacts"] != nil) {
				t.Fatalf("changes: %v", got)
			}
		})
	}
	for _, kind := range []string{"file", "artifact"} {
		for _, entry := range append(entries[:1:1], entries[1001:]...) {
			t.Run(kind+"/"+entry.Path, func(t *testing.T) {
				output := filepath.Join(t.TempDir(), "download")
				out, err := run(kind, "alpha", entry.Path, "-o", output)
				if err != nil {
					t.Fatalf("CLI: %v: %s", err, out)
				}
				got, err := os.ReadFile(output)
				if err != nil || !bytes.Equal(got, content) {
					t.Fatalf("download: %q: %v", got, err)
				}
			})
		}
	}
	t.Run("range", func(t *testing.T) {
		for _, kind := range []string{"file", "artifact"} {
			for _, tc := range []struct {
				value string
				want  []byte
			}{{"1-3", content[1:4]}, {"4-", content[4:]}, {"-4", content[len(content)-4:]}} {
				output := filepath.Join(t.TempDir(), "partial")
				out, err := run(kind, "alpha", entries[0].Path, "--range="+tc.value, "-o", output)
				if err != nil {
					t.Fatalf("CLI: %v: %s", err, out)
				}
				got, err := os.ReadFile(output)
				if err != nil || !bytes.Equal(got, tc.want) {
					t.Fatalf("range: %q: %v", got, err)
				}
			}
		}
	})
	t.Run("invalid-range", func(t *testing.T) {
		for _, value := range []string{"", "0-1,4-5", "bytes=0-1", "-", "3-1", "-0"} {
			output := filepath.Join(t.TempDir(), "existing")
			if err := os.WriteFile(output, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := run("file", "alpha", entries[0].Path, "--range="+value, "-o", output)
			if err == nil {
				t.Errorf("accepted invalid/split range %q: %s", value, out)
			}
			got, err := os.ReadFile(output)
			if err != nil || string(got) != "keep" {
				t.Errorf("range %q replaced output: %q: %v", value, got, err)
			}
		}
	})
	t.Run("archive", func(t *testing.T) {
		output := filepath.Join(t.TempDir(), "archive.tar.gz")
		out, err := run("archive", "alpha", "-o", output)
		if err != nil {
			t.Fatalf("CLI: %v: %s", err, out)
		}
		got, err := os.ReadFile(output)
		if err != nil || !bytes.Equal(got, archive.Bytes()) {
			t.Fatalf("archive: %v", err)
		}
	})
	t.Run("scope", func(t *testing.T) {
		out, err := run("info", "hidden")
		if err == nil || !bytes.Contains(out, []byte("HTTP 404")) {
			t.Fatalf("scope: %v: %s", err, out)
		}
	})
}
