package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/cca2878/crawlbox/internal/model"
)

// MigrationReport describes what Migrate did.
type MigrationReport struct {
	From, To    int
	Revisions   int
	Backup      string
	BytesBefore int64
	BytesAfter  int64
	// VacuumError is set when the conversion committed but the file could not
	// be compacted afterwards; the catalog is usable and freed pages are reused.
	VacuumError error
}

// Migrate converts the catalog at path to SchemaVersion. The caller must hold
// the data directory lock, so no manager uses the catalog meanwhile.
//
// Before any change a consistent copy is written next to the catalog as
// <path>.format<N>-<UTC time>.bak. The conversion runs in one transaction:
// interrupted, it leaves the catalog as it was. Every revision body is
// compressed from its stored bytes and proven to read back unchanged before it
// is written. A catalog already in SchemaVersion is left untouched.
func Migrate(ctx context.Context, path string) (MigrationReport, error) {
	var rep MigrationReport
	st, e := os.Stat(path)
	if e != nil {
		return rep, fmt.Errorf("catalog %s: %w", path, e)
	}
	rep.BytesBefore = st.Size()
	db, e := sql.Open("sqlite3", path)
	if e != nil {
		return rep, e
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, e = db.ExecContext(ctx, `PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL;`); e != nil {
		return rep, e
	}
	version, tables, e := format(db)
	if e != nil {
		return rep, e
	}
	rep.From, rep.To = version, version
	switch {
	case version == SchemaVersion:
		rep.BytesAfter = rep.BytesBefore
		return rep, nil
	case version > SchemaVersion:
		return rep, &FormatError{Path: path, Found: version}
	case tables == 0:
		return rep, fmt.Errorf("catalog %s holds no tables", path)
	}
	rep.Backup = fmt.Sprintf("%s.format%d-%s.bak", path, version, time.Now().UTC().Format("20060102T150405Z"))
	if _, e = db.ExecContext(ctx, "VACUUM INTO ?", rep.Backup); e != nil {
		return rep, fmt.Errorf("backup %s: %w", rep.Backup, e)
	}
	if rep.Revisions, e = migrateFormat0(ctx, db); e != nil {
		return rep, e
	}
	rep.To = SchemaVersion
	// Compaction rewrites the file so the space freed by compression returns to
	// the filesystem; it needs free space about the size of the result.
	if _, e = db.ExecContext(ctx, "VACUUM"); e == nil {
		_, e = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	rep.VacuumError = e
	if st, e = os.Stat(path); e == nil {
		rep.BytesAfter = st.Size()
	}
	return rep, nil
}

// migrateFormat0 converts the unnumbered original format, which stored
// revision bodies as plain JSON and had no run column.
func migrateFormat0(ctx context.Context, db *sql.DB) (int, error) {
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		return 0, e
	}
	defer tx.Rollback()
	for _, q := range []string{"ALTER TABLE revisions RENAME TO revisions_format0", "DROP INDEX revisions_source", revisionsTable, revisionsIndex} {
		if _, e = tx.ExecContext(ctx, q); e != nil {
			return 0, e
		}
	}
	// Bodies can be tens of megabytes, so they are read one at a time.
	rows, e := tx.QueryContext(ctx, "SELECT id FROM revisions_format0 ORDER BY rowid")
	if e != nil {
		return 0, e
	}
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return 0, e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return 0, e
	}
	for _, id := range ids {
		var source, parent, created, snapshot string
		var body []byte
		if e = tx.QueryRowContext(ctx, "SELECT source,parent,created,snapshot,body FROM revisions_format0 WHERE id=?", id).Scan(&source, &parent, &created, &snapshot, &body); e != nil {
			return 0, e
		}
		var rev model.Revision
		if e = json.Unmarshal(body, &rev); e != nil {
			return 0, fmt.Errorf("revision %s: %w", id, e)
		}
		if rev.ID != id || rev.Source != source {
			return 0, fmt.Errorf("revision %s: body does not match its row", id)
		}
		c, e := compressVerified(body)
		if e != nil {
			return 0, fmt.Errorf("revision %s: %w", id, e)
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO revisions(id,source,parent,created,snapshot,run,body) VALUES(?,?,?,?,?,?,?)", id, source, parent, created, snapshot, rev.Run, c); e != nil {
			return 0, e
		}
	}
	for _, q := range []string{
		"DROP TABLE revisions_format0",
		fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion),
	} {
		if _, e = tx.ExecContext(ctx, q); e != nil {
			return 0, e
		}
	}
	if e = tx.Commit(); e != nil {
		return 0, e
	}
	return len(ids), nil
}
