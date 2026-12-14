package catalog

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cca2878/crawlbox/internal/model"
	_ "github.com/ncruces/go-sqlite3/driver"
	"slices"
	"strings"
	"time"
)

type Store struct{ DB *sql.DB }
type Token struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Sources  []string   `json:"sources"`
	Created  time.Time  `json:"created"`
	Expires  *time.Time `json:"expires,omitempty"`
	Disabled bool       `json:"disabled"`
	Revoked  bool       `json:"revoked"`
}

func ID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func Open(path string) (*Store, error) {
	db, e := sql.Open("sqlite3", path)
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(1)
	if _, e = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA foreign_keys=ON;`); e != nil {
		db.Close()
		return nil, e
	}
	version, tables, e := format(db)
	if e == nil && version == 0 && tables == 0 {
		e = create(db, path)
	} else if e == nil && version != SchemaVersion {
		e = &FormatError{Path: path, Found: version}
	}
	if e == nil {
		// Progressively normalize legacy token records that predate the
		// disabled field so every row converges to the canonical JSON shape.
		_, e = db.Exec(`UPDATE tokens SET body=json_set(body,'$.disabled',json('false')) WHERE json_type(body,'$.disabled') IS NULL`)
	}
	if e != nil {
		db.Close()
		return nil, e
	}
	return &Store{db}, nil
}

type querier interface {
	QueryRow(string, ...any) *sql.Row
}

// format reports the stored format version and how many tables exist, which
// distinguishes a new database from one written before formats were numbered.
func format(db querier) (version, tables int, err error) {
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return
	}
	err = db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table'").Scan(&tables)
	return
}

// create writes the current schema into an empty database. It holds the write
// lock while checking, so a process opening the same new catalog concurrently
// waits and then finds it created.
func create(db *sql.DB, path string) error {
	tx, e := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelSerializable})
	if e != nil {
		return e
	}
	defer tx.Rollback()
	version, tables, e := format(tx)
	if e != nil || version == SchemaVersion {
		return e
	}
	if version != 0 || tables != 0 {
		return &FormatError{Path: path, Found: version}
	}
	if _, e = tx.Exec(schema); e != nil {
		return e
	}
	if _, e = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion)); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) Close() error { return s.DB.Close() }

// Register permanently retires removed IDs; existing IDs cannot switch plugin identity.
func (s *Store) Register(ctx context.Context, identities map[string]string) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	rows, e := tx.QueryContext(ctx, "SELECT id,identity,retired FROM sources")
	if e != nil {
		return e
	}
	type old struct {
		id, identity string
		retired      bool
	}
	var olds []old
	for rows.Next() {
		var o old
		if e = rows.Scan(&o.id, &o.identity, &o.retired); e != nil {
			rows.Close()
			return e
		}
		olds = append(olds, o)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, o := range olds {
		v, ok := identities[o.id]
		if ok && (o.retired || v != o.identity) {
			return fmt.Errorf("source %s is retired or changed plugin identity", o.id)
		}
		if !ok {
			if _, e = tx.ExecContext(ctx, "UPDATE sources SET retired=1 WHERE id=?", o.id); e != nil {
				return e
			}
		}
	}
	for id, v := range identities {
		if _, e = tx.ExecContext(ctx, "INSERT OR IGNORE INTO sources(id,identity) VALUES(?,?)", id, v); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func (s *Store) Commit(ctx context.Context, r model.Revision) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var exists int
	if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM revisions WHERE id=?", r.ID).Scan(&exists); e != nil {
		return e
	}
	if exists > 0 {
		return tx.Commit()
	}
	var head string
	e = tx.QueryRowContext(ctx, "SELECT revision FROM heads WHERE source=?", r.Source).Scan(&head)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if head != r.Parent {
		return fmt.Errorf("revision parent mismatch: %s", r.ID)
	}
	if r.Plugin.ID != "" {
		var identity string
		err := tx.QueryRowContext(ctx, "SELECT identity FROM sources WHERE id=?", r.Source).Scan(&identity)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && identity != r.Plugin.ID {
			return errors.New("historical source identity changed")
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO sources(id,identity) VALUES(?,?)", r.Source, r.Plugin.ID); err != nil {
			return err
		}
	}
	b, e := encodeRevision(r)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, "INSERT INTO revisions(id,source,parent,created,snapshot,run,body) VALUES(?,?,?,?,?,?,?)", r.ID, r.Source, r.Parent, r.CreatedAt.Format(time.RFC3339Nano), r.Snapshot, r.Run, b)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, "INSERT INTO heads VALUES(?,?) ON CONFLICT(source) DO UPDATE SET revision=excluded.revision", r.Source, r.ID)
	if e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) Head(ctx context.Context, source string) (string, error) {
	var id string
	e := s.DB.QueryRowContext(ctx, "SELECT revision FROM heads WHERE source=?", source).Scan(&id)
	return id, e
}
func (s *Store) HasRevision(ctx context.Context, source, id string) (bool, error) {
	var one int
	e := s.DB.QueryRowContext(ctx, "SELECT 1 FROM revisions WHERE source=? AND id=?", source, id).Scan(&one)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	return e == nil, e
}
func (s *Store) Revision(ctx context.Context, source, id string) (model.Revision, error) {
	var b []byte
	var r model.Revision
	var e error
	if id == "latest" {
		e = s.DB.QueryRowContext(ctx, "SELECT body FROM revisions WHERE id=(SELECT revision FROM heads WHERE source=?)", source).Scan(&b)
	} else {
		e = s.DB.QueryRowContext(ctx, "SELECT body FROM revisions WHERE source=? AND id=?", source, id).Scan(&b)
	}
	if e != nil {
		return r, e
	}
	return decodeRevision(b)
}

// RevisionsPage returns one page of a source's revisions, newest first, with
// the total. Paging in SQL keeps a single request proportional to the page
// rather than to accumulated history.
func (s *Store) RevisionsPage(ctx context.Context, source string, limit, offset int) ([]model.Revision, int, error) {
	var total int
	if e := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM revisions WHERE source=?", source).Scan(&total); e != nil {
		return nil, 0, e
	}
	rows, e := s.DB.QueryContext(ctx, "SELECT body FROM revisions WHERE source=? ORDER BY created DESC,id DESC LIMIT ? OFFSET ?", source, limit, offset)
	if e != nil {
		return nil, 0, e
	}
	defer rows.Close()
	out := []model.Revision{}
	for rows.Next() {
		var b []byte
		if e = rows.Scan(&b); e != nil {
			return nil, 0, e
		}
		r, e := decodeRevision(b)
		if e != nil {
			return nil, 0, e
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}
func (s *Store) Revisions(ctx context.Context, source string) ([]model.Revision, error) {
	rows, e := s.DB.QueryContext(ctx, "SELECT body FROM revisions WHERE source=? ORDER BY created DESC,id DESC", source)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []model.Revision{}
	for rows.Next() {
		var b []byte
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		r, e := decodeRevision(b)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) SaveRun(ctx context.Context, r model.Run) error {
	b, e := json.Marshal(r)
	if e != nil {
		return e
	}
	_, e = s.DB.ExecContext(ctx, "INSERT INTO runs VALUES(?,?) ON CONFLICT(id) DO UPDATE SET body=excluded.body", r.ID, string(b))
	return e
}
func (s *Store) Runs(ctx context.Context) ([]model.Run, error) {
	return s.RunsPage(ctx, 100, 0)
}

func (s *Store) RunCount(ctx context.Context) (int, error) {
	var count int
	err := s.DB.QueryRowContext(ctx, "SELECT count(*) FROM runs").Scan(&count)
	return count, err
}

// RunsPage uses insertion order so progress updates do not move rows between pages.
func (s *Store) RunsPage(ctx context.Context, limit, offset int) ([]model.Run, error) {
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, errors.New("invalid run pagination")
	}
	rows, e := s.DB.QueryContext(ctx, "SELECT body FROM runs ORDER BY rowid DESC LIMIT ? OFFSET ?", limit, offset)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []model.Run{}
	for rows.Next() {
		var b string
		var r model.Run
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(b), &r); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// InterruptRuns runs after snapshot recovery, so a recovered commit wins over
// a stale running/failed status left by a crash or lost snapshot acknowledgement.
func (s *Store) InterruptRuns(ctx context.Context) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	// The subquery is uncorrelated and reads the run column, so no revision body
	// is parsed: bodies list every file and runs accumulate without bound.
	_, e = tx.ExecContext(ctx, `UPDATE runs SET body=json_set(body,'$.status','succeeded','$.error','','$.finished',coalesce(json_extract(body,'$.finished'),?)) WHERE json_extract(body,'$.status') != 'succeeded' AND (id, json_extract(body,'$.source')) IN (SELECT run, source FROM revisions)`, now)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, `UPDATE runs SET body=json_set(body,'$.status','interrupted','$.finished',?) WHERE json_extract(body,'$.status') IN ('queued','running','validating','snapshotting','committing')`, now)
	if e != nil {
		return e
	}
	return tx.Commit()
}

// ErrTokenInactive reports an attempt to modify a revoked or expired token.
var ErrTokenInactive = errors.New("token is revoked or expired")

func normalizeSources(sources []string) []string {
	out := append([]string(nil), sources...)
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *Store) CreateToken(ctx context.Context, name string, sources []string, expires *time.Time) (Token, string, error) {
	sources = normalizeSources(sources)
	t := Token{ID: ID(), Name: strings.TrimSpace(name), Sources: sources, Created: time.Now().UTC(), Expires: expires}
	if t.Name == "" || len(t.Name) > 100 || len(sources) == 0 {
		return t, "", errors.New("name and sources required")
	}
	if expires != nil && !expires.After(t.Created) {
		return t, "", errors.New("expiry must be in future")
	}
	for _, id := range sources {
		var n int
		if e := s.DB.QueryRowContext(ctx, "SELECT count(*) FROM sources WHERE id=? AND retired=0", id).Scan(&n); e != nil {
			return t, "", e
		}
		if n == 0 {
			return t, "", errors.New("unknown source")
		}
	}
	secret := make([]byte, 32)
	if _, e := rand.Read(secret); e != nil {
		return t, "", e
	}
	value := hex.EncodeToString(secret)
	sum := sha256.Sum256([]byte(value))
	b, _ := json.Marshal(t)
	_, e := s.DB.ExecContext(ctx, "INSERT INTO tokens VALUES(?,?,?)", t.ID, sum[:], string(b))
	return t, t.ID + "." + value, e
}
func (s *Store) Authenticate(ctx context.Context, value string) (Token, error) {
	var t Token
	parts := strings.Split(value, ".")
	if len(parts) != 2 || len(parts[0]) != 32 || len(parts[1]) != 64 {
		return t, errors.New("unauthorized")
	}
	var digest []byte
	var b string
	e := s.DB.QueryRowContext(ctx, "SELECT digest,body FROM tokens WHERE id=?", parts[0]).Scan(&digest, &b)
	if e != nil {
		return t, errors.New("unauthorized")
	}
	sum := sha256.Sum256([]byte(parts[1]))
	if subtle.ConstantTimeCompare(digest, sum[:]) != 1 {
		return t, errors.New("unauthorized")
	}
	if e = json.Unmarshal([]byte(b), &t); e != nil {
		return t, e
	}
	if t.Revoked || t.Disabled || (t.Expires != nil && !time.Now().Before(*t.Expires)) {
		return t, errors.New("unauthorized")
	}
	return t, nil
}
func (s *Store) Tokens(ctx context.Context) ([]Token, error) {
	rows, e := s.DB.QueryContext(ctx, "SELECT body FROM tokens ORDER BY rowid DESC")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Token{}
	for rows.Next() {
		var b string
		var t Token
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(b), &t); e != nil {
			return nil, e
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (s *Store) Revoke(ctx context.Context, id string) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var b string
	if e := tx.QueryRowContext(ctx, "SELECT body FROM tokens WHERE id=?", id).Scan(&b); e != nil {
		return e
	}
	var t Token
	if e := json.Unmarshal([]byte(b), &t); e != nil {
		return e
	}
	t.Revoked = true
	bts, _ := json.Marshal(t)
	if _, e := tx.ExecContext(ctx, "UPDATE tokens SET body=? WHERE id=?", string(bts), id); e != nil {
		return e
	}
	return tx.Commit()
}

// UpdateTokenSources updates the authorized source set of an active token in
// place without changing its secret digest. Newly added sources must be active
// (retired=0); previously authorized retired sources may be kept or removed.
func (s *Store) UpdateTokenSources(ctx context.Context, id string, sources []string) error {
	sources = normalizeSources(sources)
	if len(sources) == 0 {
		return errors.New("sources required")
	}
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var b string
	if e := tx.QueryRowContext(ctx, "SELECT body FROM tokens WHERE id=?", id).Scan(&b); e != nil {
		return e
	}
	var t Token
	if e := json.Unmarshal([]byte(b), &t); e != nil {
		return e
	}
	if t.Revoked || (t.Expires != nil && !time.Now().Before(*t.Expires)) {
		return ErrTokenInactive
	}
	for _, src := range sources {
		if slices.Contains(t.Sources, src) {
			continue
		}
		var n int
		if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM sources WHERE id=? AND retired=0", src).Scan(&n); e != nil {
			return e
		}
		if n == 0 {
			return errors.New("unknown source")
		}
	}
	t.Sources = sources
	bts, _ := json.Marshal(t)
	if _, e := tx.ExecContext(ctx, "UPDATE tokens SET body=? WHERE id=?", string(bts), id); e != nil {
		return e
	}
	return tx.Commit()
}

// SetTokenDisabled pauses or resumes an active token without changing its
// secret digest or authorized sources. Revoked and expired tokens cannot be
// modified.
func (s *Store) SetTokenDisabled(ctx context.Context, id string, disabled bool) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var b string
	if e := tx.QueryRowContext(ctx, "SELECT body FROM tokens WHERE id=?", id).Scan(&b); e != nil {
		return e
	}
	var t Token
	if e := json.Unmarshal([]byte(b), &t); e != nil {
		return e
	}
	if t.Revoked || (t.Expires != nil && !time.Now().Before(*t.Expires)) {
		return ErrTokenInactive
	}
	t.Disabled = disabled
	bts, _ := json.Marshal(t)
	if _, e := tx.ExecContext(ctx, "UPDATE tokens SET body=? WHERE id=?", string(bts), id); e != nil {
		return e
	}
	return tx.Commit()
}

// BoolSetting reads management settings; they are not part of business snapshots.
func (s *Store) BoolSetting(ctx context.Context, key string) (bool, error) {
	var value bool
	err := s.DB.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return value, err
}
func (s *Store) SetBoolSetting(ctx context.Context, key string, value bool) error {
	_, err := s.DB.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
	return err
}
