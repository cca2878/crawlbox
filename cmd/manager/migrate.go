package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/cca2878/crawlbox/internal/catalog"
)

// migrateCatalog converts the catalog in a data directory to the current
// format. It takes the data directory lock, so it refuses to run beside a
// manager using the same catalog.
func migrateCatalog(ctx context.Context, data string, out io.Writer) error {
	lock, e := os.OpenFile(filepath.Join(data, "manager.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer lock.Close()
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		return fmt.Errorf("data directory %s is in use; stop the manager before migrating: %w", data, e)
	}
	path := filepath.Join(data, "catalog.sqlite")
	rep, e := catalog.Migrate(ctx, path)
	if e != nil {
		return e
	}
	if rep.From == rep.To {
		_, e = fmt.Fprintf(out, "Catalog %s is already in format %d; nothing to do.\n", path, rep.To)
		return e
	}
	_, e = fmt.Fprintf(out, "Converted catalog %s from format %d to %d: %d revisions, %d bytes before, %d bytes after.\nBackup of the original: %s\n",
		path, rep.From, rep.To, rep.Revisions, rep.BytesBefore, rep.BytesAfter, rep.Backup)
	if e == nil && rep.VacuumError != nil {
		_, e = fmt.Fprintf(out, "The catalog is converted, but compacting it failed (%v); freed space is reused by later writes.\n", rep.VacuumError)
	}
	return e
}
