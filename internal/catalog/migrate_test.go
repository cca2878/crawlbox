package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cca2878/crawlbox/internal/model"
	"github.com/cca2878/crawlbox/internal/wire"
)

// format0 is the schema written before catalog formats were numbered.
const format0 = `CREATE TABLE sources(id TEXT PRIMARY KEY, identity TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE revisions(id TEXT PRIMARY KEY, source TEXT NOT NULL, parent TEXT NOT NULL, created TEXT NOT NULL, snapshot TEXT NOT NULL, body TEXT NOT NULL);
 CREATE INDEX revisions_source ON revisions(source,created);
 CREATE TABLE heads(source TEXT PRIMARY KEY, revision TEXT NOT NULL);
 CREATE TABLE runs(id TEXT PRIMARY KEY, body TEXT NOT NULL);
 CREATE TABLE settings(key TEXT PRIMARY KEY, value INTEGER NOT NULL);
 CREATE TABLE tokens(id TEXT PRIMARY KEY, digest BLOB NOT NULL, body TEXT NOT NULL);`

type legacy struct {
	revisions map[string]model.Revision
	bodies    map[string]string
	runs      map[string]string
}

// writeFormat0 builds a catalog in the original format: plain JSON revision
// bodies and no run column.
func writeFormat0(t *testing.T, path string) legacy {
	t.Helper()
	db, e := sql.Open("sqlite3", path)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if _, e = db.Exec(format0); e != nil {
		t.Fatal(e)
	}
	files := make([]wire.Entry, 3000)
	for i := range files {
		files[i] = wire.Entry{Path: fmt.Sprintf("assets/item_%05d.bin", i), Size: int64(i), SHA256: fmt.Sprintf("%064x", i)}
	}
	l := legacy{revisions: map[string]model.Revision{}, bodies: map[string]string{}, runs: map[string]string{}}
	created := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for i, r := range []model.Revision{
		{ID: "a1", Source: "alpha", Run: "run-a1", Snapshot: "s1", Files: files},
		{ID: "a2", Source: "alpha", Parent: "a1", Run: "run-a2", Snapshot: "s2", Files: files, Changes: []model.Change{{Path: files[0].Path, Kind: "modified", Before: "x", After: "y"}}},
		{ID: "b1", Source: "beta", Snapshot: "s3", Tags: []string{"t"}},
	} {
		r.CreatedAt = created.Add(time.Duration(i) * time.Hour)
		r.State, r.Metadata = json.RawMessage(`{"k":1}`), json.RawMessage("null")
		b, _ := json.Marshal(r)
		if _, e = db.Exec("INSERT INTO revisions VALUES(?,?,?,?,?,?)", r.ID, r.Source, r.Parent, r.CreatedAt.Format(time.RFC3339Nano), r.Snapshot, string(b)); e != nil {
			t.Fatal(e)
		}
		l.revisions[r.ID], l.bodies[r.ID] = r, string(b)
	}
	for _, q := range []string{"INSERT INTO heads VALUES('alpha','a2'),('beta','b1')", "INSERT INTO sources(id,identity) VALUES('alpha','p'),('beta','p')"} {
		if _, e = db.Exec(q); e != nil {
			t.Fatal(e)
		}
	}
	for id, status := range map[string]string{"run-a2": "snapshotting", "idle": "no_change"} {
		b, _ := json.Marshal(model.Run{ID: id, Source: "alpha", Status: status, Started: created})
		if _, e = db.Exec("INSERT INTO runs VALUES(?,?)", id, string(b)); e != nil {
			t.Fatal(e)
		}
		l.runs[id] = string(b)
	}
	return l
}

func userVersion(t *testing.T, path string) int {
	t.Helper()
	db, e := sql.Open("sqlite3", path)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	var v int
	if e = db.QueryRow("PRAGMA user_version").Scan(&v); e != nil {
		t.Fatal(e)
	}
	return v
}

func schemaOf(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, e := db.Query("SELECT type,name,tbl_name,sql FROM sqlite_master ORDER BY type,name")
	if e != nil {
		t.Fatal(e)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ, name, tbl string
		var q sql.NullString
		if e = rows.Scan(&typ, &name, &tbl, &q); e != nil {
			t.Fatal(e)
		}
		out = append(out, strings.Join([]string{typ, name, tbl, strings.Join(strings.Fields(q.String), " ")}, "|"))
	}
	return strings.Join(out, "\n")
}

// TestOpenRefusesOtherFormats pins that the manager neither reads nor upgrades
// a catalog in another format: it stops and names the migration command.
func TestOpenRefusesOtherFormats(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.sqlite")
	writeFormat0(t, old)
	_, e := Open(old)
	var fe *FormatError
	if !errors.As(e, &fe) || fe.Found != 0 || !strings.Contains(e.Error(), "migrate-catalog") {
		t.Fatalf("format 0 opened: %v", e)
	}
	if userVersion(t, old) != 0 {
		t.Fatal("refusal must not modify the catalog")
	}
	fresh := filepath.Join(dir, "fresh.sqlite")
	s, e := Open(fresh)
	if e != nil {
		t.Fatal(e)
	}
	_ = s.Close()
	if userVersion(t, fresh) != SchemaVersion {
		t.Fatal("new catalog not stamped with the current format")
	}
	db, _ := sql.Open("sqlite3", fresh)
	_, _ = db.Exec(fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion+1))
	_ = db.Close()
	if _, e = Open(fresh); !errors.As(e, &fe) || !strings.Contains(e.Error(), "newer") {
		t.Fatalf("newer format opened: %v", e)
	}
}

// TestMigrateFormat0 covers the conversion: a faithful backup, revisions that
// read back identically, untouched runs, the same schema a new catalog has, and
// a second run that changes nothing.
func TestMigrateFormat0(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.sqlite")
	l := writeFormat0(t, path)
	ctx := context.Background()
	rep, e := Migrate(ctx, path)
	if e != nil {
		t.Fatal(e)
	}
	if rep.From != 0 || rep.To != SchemaVersion || rep.Revisions != 3 || rep.VacuumError != nil {
		t.Fatalf("report %+v", rep)
	}
	if userVersion(t, rep.Backup) != 0 {
		t.Fatal("backup is not the original format")
	}
	backup, _ := sql.Open("sqlite3", rep.Backup)
	for id, body := range l.bodies {
		var got string
		if e = backup.QueryRow("SELECT body FROM revisions WHERE id=?", id).Scan(&got); e != nil || got != body {
			t.Fatalf("backup revision %s differs: %v", id, e)
		}
	}
	_ = backup.Close()

	s, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for id, built := range l.revisions {
		// What the original format read back is the reference, not the value
		// the fixture marshalled: JSON round trips normalise some fields.
		var want model.Revision
		if e = json.Unmarshal([]byte(l.bodies[id]), &want); e != nil {
			t.Fatal(e)
		}
		got, e := s.Revision(ctx, built.Source, id)
		if e != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("revision %s differs from its original body: %v", id, e)
		}
		var run string
		var blob []byte
		if e = s.DB.QueryRow("SELECT run,body FROM revisions WHERE id=?", id).Scan(&run, &blob); e != nil {
			t.Fatal(e)
		}
		raw, e := decoder.DecodeAll(blob, nil)
		if e != nil || string(raw) != l.bodies[id] || run != want.Run {
			t.Fatalf("revision %s stored body or run changed: %v", id, e)
		}
		if len(blob) >= len(l.bodies[id]) && len(want.Files) > 0 {
			t.Fatalf("revision %s not compressed: %d >= %d", id, len(blob), len(l.bodies[id]))
		}
	}
	for id, body := range l.runs {
		var got string
		if e = s.DB.QueryRow("SELECT body FROM runs WHERE id=?", id).Scan(&got); e != nil || got != body {
			t.Fatalf("run %s changed: %v", id, e)
		}
	}
	fresh, e := Open(filepath.Join(t.TempDir(), "fresh.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer fresh.Close()
	if a, b := schemaOf(t, s.DB), schemaOf(t, fresh.DB); a != b {
		t.Fatalf("migrated schema differs from a new catalog:\n%s\n---\n%s", a, b)
	}
	// The run column now matches the interrupted run to its committed revision.
	if e = s.InterruptRuns(ctx); e != nil {
		t.Fatal(e)
	}
	var status string
	if e = s.DB.QueryRow("SELECT json_extract(body,'$.status') FROM runs WHERE id='run-a2'").Scan(&status); e != nil || status != "succeeded" {
		t.Fatalf("committed run status %q %v", status, e)
	}
	_ = s.Close()

	again, e := Migrate(ctx, path)
	if e != nil || again.From != SchemaVersion || again.Backup != "" {
		t.Fatalf("second migration %+v %v", again, e)
	}
}

// TestMigrateRefuses covers inputs Migrate must not touch.
func TestMigrateRefuses(t *testing.T) {
	dir := t.TempDir()
	if _, e := Migrate(context.Background(), filepath.Join(dir, "missing.sqlite")); e == nil {
		t.Fatal("missing catalog accepted")
	}
	if _, e := os.Stat(filepath.Join(dir, "missing.sqlite")); e == nil {
		t.Fatal("migration created a catalog")
	}
	newer := filepath.Join(dir, "newer.sqlite")
	s, e := Open(newer)
	if e != nil {
		t.Fatal(e)
	}
	_, _ = s.DB.Exec(fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion+1))
	_ = s.Close()
	var fe *FormatError
	if _, e = Migrate(context.Background(), newer); !errors.As(e, &fe) {
		t.Fatalf("newer catalog accepted: %v", e)
	}
	if matches, _ := filepath.Glob(newer + ".*.bak"); len(matches) != 0 {
		t.Fatal("refused migration wrote a backup")
	}
}

// TestConcurrentOpenOfNewCatalog covers several processes opening the same new
// catalog at once: exactly one creates it and the others open what it created.
func TestConcurrentOpenOfNewCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.sqlite")
	// An empty database already in WAL mode isolates schema creation: switching
	// journal modes concurrently is a separate SQLite constraint.
	db, e := sql.Open("sqlite3", path)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec("PRAGMA journal_mode=WAL"); e != nil {
		t.Fatal(e)
	}
	_ = db.Close()
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() {
			s, e := Open(path)
			if e == nil {
				e = s.Close()
			}
			errs <- e
		}()
	}
	for range cap(errs) {
		if e := <-errs; e != nil {
			t.Fatal(e)
		}
	}
	if userVersion(t, path) != SchemaVersion {
		t.Fatal("catalog not created in the current format")
	}
}
