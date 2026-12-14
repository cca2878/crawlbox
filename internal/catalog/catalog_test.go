package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cca2878/crawlbox/internal/model"
	"github.com/cca2878/crawlbox/internal/wire"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTokenLifecycleAndRetirement(t *testing.T) {
	p := filepath.Join(t.TempDir(), "catalog.db")
	s, e := Open(p)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e = s.Register(ctx, map[string]string{"one": "fixture", "two": "fixture"}); e != nil {
		t.Fatal(e)
	}
	expiry := time.Now().Add(time.Hour)
	token, secret, e := s.CreateToken(ctx, "reader", []string{"one"}, &expiry)
	if e != nil {
		t.Fatal(e)
	}
	got, e := s.Authenticate(ctx, secret)
	if e != nil || len(got.Sources) != 1 || got.Sources[0] != "one" {
		t.Fatalf("auth %+v %v", got, e)
	}
	var digest, body string
	if e = s.DB.QueryRow("SELECT hex(digest),body FROM tokens WHERE id=?", token.ID).Scan(&digest, &body); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(body, strings.Split(secret, ".")[1]) || len(digest) != 64 {
		t.Fatal("plaintext storage")
	}
	if _, e = s.Authenticate(ctx, secret+"bad"); e == nil {
		t.Fatal("bad token authenticated")
	}
	if e = s.Revoke(ctx, token.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Authenticate(ctx, secret); e == nil {
		t.Fatal("revoked token authenticated")
	}
	if e = s.Register(ctx, map[string]string{"two": "fixture"}); e != nil {
		t.Fatal(e)
	}
	if e = s.Register(ctx, map[string]string{"one": "fixture", "two": "fixture"}); e == nil {
		t.Fatal("retired source reintroduced")
	}
	_ = os.Chmod(p, 0600)
}

func TestUpdateTokenSources(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "catalog.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e = s.Register(ctx, map[string]string{"alpha": "fixture", "beta": "fixture", "gamma": "fixture"}); e != nil {
		t.Fatal(e)
	}
	tok, secret, e := s.CreateToken(ctx, "reader", []string{"alpha"}, nil)
	if e != nil {
		t.Fatal(e)
	}
	// Add a new active source with duplicates; original secret remains valid.
	if e = s.UpdateTokenSources(ctx, tok.ID, []string{"beta", "alpha", "beta"}); e != nil {
		t.Fatal(e)
	}
	got, e := s.Authenticate(ctx, secret)
	if e != nil || !slices.Equal(got.Sources, []string{"alpha", "beta"}) {
		t.Fatalf("updated auth %+v %v", got, e)
	}
	// Empty or unknown sources are rejected.
	if e = s.UpdateTokenSources(ctx, tok.ID, nil); e == nil {
		t.Fatal("empty sources accepted")
	}
	if e = s.UpdateTokenSources(ctx, tok.ID, []string{"missing"}); e == nil {
		t.Fatal("unknown source accepted")
	}
	if e = s.UpdateTokenSources(ctx, "missing-token", []string{"alpha"}); !errors.Is(e, sql.ErrNoRows) {
		t.Fatalf("missing token error %v", e)
	}
	// Retire beta: existing token may keep beta while adding gamma, or drop beta,
	// but another token cannot newly add retired beta.
	if e = s.Register(ctx, map[string]string{"alpha": "fixture", "gamma": "fixture"}); e != nil {
		t.Fatal(e)
	}
	if e = s.UpdateTokenSources(ctx, tok.ID, []string{"beta", "gamma"}); e != nil {
		t.Fatalf("keep retired source while adding active: %v", e)
	}
	got, e = s.Authenticate(ctx, secret)
	if e != nil || !slices.Equal(got.Sources, []string{"beta", "gamma"}) {
		t.Fatalf("kept retired auth %+v %v", got, e)
	}
	other, _, e := s.CreateToken(ctx, "other", []string{"alpha"}, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.UpdateTokenSources(ctx, other.ID, []string{"alpha", "beta"}); e == nil {
		t.Fatal("newly added retired source accepted")
	}
	// Revoked and expired tokens cannot be modified.
	if e = s.Revoke(ctx, tok.ID); e != nil {
		t.Fatal(e)
	}
	if e = s.UpdateTokenSources(ctx, tok.ID, []string{"alpha"}); !errors.Is(e, ErrTokenInactive) {
		t.Fatalf("revoked update %v", e)
	}
	past := time.Now().Add(-time.Minute)
	other.Expires = &past
	b, _ := json.Marshal(other)
	if _, e = s.DB.Exec("UPDATE tokens SET body=? WHERE id=?", string(b), other.ID); e != nil {
		t.Fatal(e)
	}
	if e = s.UpdateTokenSources(ctx, other.ID, []string{"gamma"}); !errors.Is(e, ErrTokenInactive) {
		t.Fatalf("expired update %v", e)
	}
}

func TestTokenDisableAndLegacyBackfill(t *testing.T) {
	p := filepath.Join(t.TempDir(), "catalog.db")
	s, e := Open(p)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if e = s.Register(ctx, map[string]string{"alpha": "fixture", "beta": "fixture"}); e != nil {
		t.Fatal(e)
	}
	tok, secret, e := s.CreateToken(ctx, "reader", []string{"alpha"}, nil)
	if e != nil {
		t.Fatal(e)
	}
	// Simulate a legacy row written before the disabled field existed.
	if _, e = s.DB.Exec(`UPDATE tokens SET body=json_remove(body,'$.disabled') WHERE id=?`, tok.ID); e != nil {
		t.Fatal(e)
	}
	var beforeType sql.NullString
	if e = s.DB.QueryRow(`SELECT json_type(body,'$.disabled') FROM tokens WHERE id=?`, tok.ID).Scan(&beforeType); e != nil || beforeType.Valid {
		t.Fatalf("legacy setup %+v %v", beforeType, e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}

	// Reopening backfills $.disabled as JSON false without breaking auth.
	s, e = Open(p)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	var afterType string
	var afterVal bool
	if e = s.DB.QueryRow(`SELECT json_type(body,'$.disabled'), json_extract(body,'$.disabled') FROM tokens WHERE id=?`, tok.ID).Scan(&afterType, &afterVal); e != nil {
		t.Fatal(e)
	}
	if afterType != "false" || afterVal {
		t.Fatalf("backfilled disabled %q %v", afterType, afterVal)
	}
	if _, e = s.Authenticate(ctx, secret); e != nil {
		t.Fatalf("auth after backfill %v", e)
	}

	// Disable blocks auth while preserving and still allowing scope edits.
	if e = s.SetTokenDisabled(ctx, tok.ID, true); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Authenticate(ctx, secret); e == nil {
		t.Fatal("disabled token authenticated")
	}
	if e = s.UpdateTokenSources(ctx, tok.ID, []string{"alpha", "beta"}); e != nil {
		t.Fatalf("edit disabled token sources %v", e)
	}
	// Re-enabling restores auth with the updated scopes.
	if e = s.SetTokenDisabled(ctx, tok.ID, false); e != nil {
		t.Fatal(e)
	}
	got, e := s.Authenticate(ctx, secret)
	if e != nil || !slices.Equal(got.Sources, []string{"alpha", "beta"}) {
		t.Fatalf("re-enabled auth %+v %v", got, e)
	}

	// Revoked, expired and missing tokens cannot be toggled.
	if e = s.SetTokenDisabled(ctx, "missing", true); !errors.Is(e, sql.ErrNoRows) {
		t.Fatalf("missing token %v", e)
	}
	if e = s.Revoke(ctx, tok.ID); e != nil {
		t.Fatal(e)
	}
	if e = s.SetTokenDisabled(ctx, tok.ID, false); !errors.Is(e, ErrTokenInactive) {
		t.Fatalf("revoked toggle %v", e)
	}
}
func TestExpiryAndRevisionCommit(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e = s.Register(ctx, map[string]string{"one": "fixture"}); e != nil {
		t.Fatal(e)
	}
	expires := time.Now().Add(time.Hour)
	tok, secret, e := s.CreateToken(ctx, "x", []string{"one"}, &expires)
	if e != nil {
		t.Fatal(e)
	}
	past := time.Now().Add(-time.Hour)
	tok.Expires = &past
	b, _ := json.Marshal(tok)
	if _, e = s.DB.Exec("UPDATE tokens SET body=? WHERE id=?", string(b), tok.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Authenticate(ctx, secret); e == nil {
		t.Fatal("expired token accepted")
	}
	r := model.Revision{ID: "first", Source: "one", State: json.RawMessage(`{"cursor":1}`), Snapshot: "snap", CreatedAt: time.Now()}
	if e = s.Commit(ctx, r); e != nil {
		t.Fatal(e)
	}
	if e = s.Commit(ctx, r); e != nil {
		t.Fatal(e)
	}
	r.ID = "second"
	if e = s.Commit(ctx, r); e == nil {
		t.Fatal("stale candidate committed")
	}
	r.Parent = "first"
	if e = s.Commit(ctx, r); e != nil {
		t.Fatal(e)
	}
}

// TestRevisionsPagination covers paging in SQL. An unbounded listing grows with
// accumulated history, so each request must cost the page rather than the
// whole source.
func TestRevisionsPagination(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e = s.Register(ctx, map[string]string{"one": "fixture"}); e != nil {
		t.Fatal(e)
	}
	base := time.Now().UTC()
	for i := range 5 {
		rev := model.Revision{ID: fmt.Sprintf("rev%d", i), Source: "one", CreatedAt: base.Add(time.Duration(i) * time.Minute),
			Snapshot: fmt.Sprintf("snap%d", i), State: json.RawMessage("null"), Metadata: json.RawMessage("null")}
		if i > 0 {
			rev.Parent = fmt.Sprintf("rev%d", i-1)
		}
		if e = s.Commit(ctx, rev); e != nil {
			t.Fatal(e)
		}
	}
	// Newest first, and the total reports the whole source rather than the page.
	first, total, e := s.RevisionsPage(ctx, "one", 2, 0)
	if e != nil {
		t.Fatal(e)
	}
	if total != 5 || len(first) != 2 || first[0].ID != "rev4" || first[1].ID != "rev3" {
		t.Fatalf("first page %+v total=%d", ids(first), total)
	}
	next, _, e := s.RevisionsPage(ctx, "one", 2, 2)
	if e != nil {
		t.Fatal(e)
	}
	if len(next) != 2 || next[0].ID != "rev2" {
		t.Fatalf("second page %v", ids(next))
	}
	past, _, e := s.RevisionsPage(ctx, "one", 2, 5)
	if e != nil {
		t.Fatal(e)
	}
	if len(past) != 0 {
		t.Fatalf("offset past the end must be empty: %v", ids(past))
	}
	none, total, e := s.RevisionsPage(ctx, "absent", 10, 0)
	if e != nil || total != 0 || len(none) != 0 {
		t.Fatalf("unknown source %v %d %v", ids(none), total, e)
	}
	head, e := s.Head(ctx, "one")
	if e != nil || head != "rev4" {
		t.Fatalf("head %q %v", head, e)
	}
	if _, e := s.Head(ctx, "absent"); e == nil {
		t.Fatal("absent source head succeeded")
	}
	if ok, e := s.HasRevision(ctx, "one", "rev2"); e != nil || !ok {
		t.Fatalf("existing revision %v %v", ok, e)
	}
	if ok, e := s.HasRevision(ctx, "one", "missing"); e != nil || ok {
		t.Fatalf("missing revision %v %v", ok, e)
	}
	if ok, e := s.HasRevision(ctx, "other", "rev2"); e != nil || ok {
		t.Fatalf("wrong source revision %v %v", ok, e)
	}
}

func ids(list []model.Revision) []string {
	out := []string{}
	for _, r := range list {
		out = append(out, r.ID)
	}
	return out
}

// TestInterruptRuns covers startup reconciliation: a run whose revision was
// committed is succeeded whatever status it was left in, an unfinished run
// without one is interrupted, and a revision only matches a run of its source.
func TestInterruptRuns(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e = s.Register(ctx, map[string]string{"one": "fixture", "two": "fixture"}); e != nil {
		t.Fatal(e)
	}
	for _, r := range []model.Revision{
		{ID: "r1", Run: "committed", Source: "one", Snapshot: "s1"},
		{ID: "r2", Run: "failed-committed", Source: "one", Parent: "r1", Snapshot: "s2"},
		{ID: "r3", Run: "other-source", Source: "two", Snapshot: "s3"},
	} {
		r.CreatedAt, r.State, r.Metadata = time.Now().UTC(), json.RawMessage("null"), json.RawMessage("null")
		if e = s.Commit(ctx, r); e != nil {
			t.Fatal(e)
		}
	}
	runs := map[string]string{"committed": "snapshotting", "failed-committed": "failed", "other-source": "running", "busy": "running", "unchanged": "no_change", "failed": "failed"}
	for id, status := range runs {
		if e = s.SaveRun(ctx, model.Run{ID: id, Source: "one", Status: status, Error: "x", Started: time.Now().UTC()}); e != nil {
			t.Fatal(e)
		}
	}
	if e = s.InterruptRuns(ctx); e != nil {
		t.Fatal(e)
	}
	want := map[string]string{"committed": "succeeded", "failed-committed": "succeeded", "other-source": "interrupted", "busy": "interrupted", "unchanged": "no_change", "failed": "failed"}
	for id, status := range want {
		var b string
		if e = s.DB.QueryRow("SELECT body FROM runs WHERE id=?", id).Scan(&b); e != nil {
			t.Fatal(e)
		}
		var r model.Run
		if e = json.Unmarshal([]byte(b), &r); e != nil {
			t.Fatal(e)
		}
		touched := status != runs[id]
		if r.Status != status || touched != (r.Finished != nil) || (status == "succeeded") != (r.Error == "") {
			t.Errorf("%s: %+v, want status %s", id, r, status)
		}
	}
}

// TestInterruptRunsScalesWithHistory pins that reconciliation reads each
// revision once. Runs accumulate with every scheduled collection and revision
// bodies list every file, so parsing the revisions per run stalls startup.
func TestInterruptRunsScalesWithHistory(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx := context.Background()
	if e = s.Register(ctx, map[string]string{"one": "fixture"}); e != nil {
		t.Fatal(e)
	}
	files := make([]wire.Entry, 5000)
	for i := range files {
		files[i] = wire.Entry{Path: fmt.Sprintf("a/resource_%06d.unity3d", i), Size: int64(i), SHA256: strings.Repeat("0", 64)}
	}
	parent := ""
	// More revisions than SQLite keeps parsed JSON values for.
	for i := range 8 {
		r := model.Revision{ID: fmt.Sprintf("r%d", i), Run: fmt.Sprintf("run%d", i), Source: "one", Parent: parent, Snapshot: fmt.Sprintf("s%d", i),
			CreatedAt: time.Now().UTC(), State: json.RawMessage("null"), Metadata: json.RawMessage("null"), Files: files}
		if e = s.Commit(ctx, r); e != nil {
			t.Fatal(e)
		}
		parent = r.ID
	}
	tx, e := s.DB.Begin()
	if e != nil {
		t.Fatal(e)
	}
	for i := range 2000 {
		b, _ := json.Marshal(model.Run{ID: fmt.Sprintf("idle%d", i), Source: "one", Status: "no_change", Started: time.Now().UTC()})
		if _, e = tx.Exec("INSERT INTO runs VALUES(?,?)", fmt.Sprintf("idle%d", i), string(b)); e != nil {
			t.Fatal(e)
		}
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	start := time.Now()
	if e = s.InterruptRuns(ctx); e != nil {
		t.Fatal(e)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("reconciliation took %v", d)
	}
}
