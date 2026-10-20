package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cca2878/crawlbox/internal/catalog"
)

// TestMigrateCatalogRequiresStoppedManager pins that the migration never runs
// beside a manager holding the same data directory.
func TestMigrateCatalogRequiresStoppedManager(t *testing.T) {
	data := t.TempDir()
	s, e := catalog.Open(filepath.Join(data, "catalog.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	_ = s.Close()
	lock, e := os.OpenFile(filepath.Join(data, "manager.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	if e = migrateCatalog(context.Background(), data, &out); e == nil || !strings.Contains(e.Error(), "stop the manager") {
		t.Fatalf("ran beside a running manager: %v", e)
	}
	_ = lock.Close()
	if e = migrateCatalog(context.Background(), data, &out); e != nil || !strings.Contains(out.String(), "nothing to do") {
		t.Fatalf("current catalog: %v %q", e, out.String())
	}
}
