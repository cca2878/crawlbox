package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cca2878/crawlbox/internal/catalog"
	"github.com/cca2878/crawlbox/internal/config"
	"github.com/cca2878/crawlbox/internal/fileutil"
	"github.com/cca2878/crawlbox/internal/kopia"
	"github.com/cca2878/crawlbox/internal/model"
	rt "github.com/cca2878/crawlbox/internal/runtime"
	"github.com/cca2878/crawlbox/internal/wire"
	"github.com/robfig/cron/v3"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

type Loaded struct {
	Config     config.Source
	Descriptor wire.Descriptor
	Wasm       []byte
}
type App struct {
	Config     config.Config
	Store      *catalog.Store
	Backend    kopia.Backend
	Sources    map[string]Loaded
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	active     map[string]string
	blocked    map[string]bool
	controls   map[string]*runControl
	slots      chan struct{}
	wg         sync.WaitGroup
	cron       *cron.Cron
	entries    map[string]cron.EntryID
	cacheSlots map[string]chan struct{}
}

func New(ctx context.Context, c config.Config, store *catalog.Store, backend kopia.Backend) (*App, error) {
	ctx, cancel := context.WithCancel(ctx)
	a := &App{Config: c, Store: store, Backend: backend, Sources: map[string]Loaded{}, ctx: ctx, cancel: cancel, active: map[string]string{}, blocked: map[string]bool{}, controls: map[string]*runControl{}, cacheSlots: map[string]chan struct{}{}, slots: make(chan struct{}, c.Parallel), cron: cron.New(), entries: map[string]cron.EntryID{}}
	for _, p := range []string{"staging", "current", "cache"} {
		if e := os.MkdirAll(filepath.Join(c.DataDir, p), 0700); e != nil {
			cancel()
			return nil, e
		}
	}
	if e := rt.SetCacheDir(filepath.Join(c.DataDir, "plugin-cache")); e != nil {
		cancel()
		return nil, e
	}
	identities := map[string]string{}
	digests := make([]string, 0, len(c.Sources))
	for _, s := range c.Sources {
		digests = append(digests, s.SHA256)
		d, b, e := rt.Load(ctx, s)
		if e != nil {
			cancel()
			return nil, fmt.Errorf("load %s: %w", s.ID, e)
		}
		a.Sources[s.ID] = Loaded{s, d, b}
		slog.Info("source loaded", "source", s.ID, "plugin", d.ID)
		identities[s.ID] = d.ID
	}
	// Every configured plugin has loaded, so a compilation for any other is unused.
	if e := rt.PruneCache(digests); e != nil {
		slog.Warn("plugin compilation cache cleanup failed", "error", e)
	}
	if e := a.Recover(ctx); e != nil {
		cancel()
		return nil, e
	}
	if e := store.Register(ctx, identities); e != nil {
		cancel()
		return nil, e
	}
	if e := store.InterruptRuns(ctx); e != nil {
		cancel()
		return nil, e
	}
	// No candidate or restore directory is needed after recovery finishes.
	if entries, e := os.ReadDir(filepath.Join(c.DataDir, "staging")); e == nil {
		for _, entry := range entries {
			if e = os.RemoveAll(filepath.Join(c.DataDir, "staging", entry.Name())); e != nil {
				cancel()
				return nil, e
			}
		}
	}
	return a, nil
}
func (a *App) Start() error {
	for id, s := range a.Sources {
		if s.Config.Schedule == "" {
			continue
		}
		id := id
		entry, e := a.cron.AddFunc("CRON_TZ="+s.Config.Timezone+" "+s.Config.Schedule, func() {
			if _, err := a.Trigger(id); err != nil {
				slog.Warn("scheduled collection could not be queued", "source", id)
			}
		})
		if e != nil {
			return e
		}
		a.entries[id] = entry
	}
	a.cron.Start()
	for id := range a.entries {
		slog.Info("source scheduled", "source", id, "next_run", a.Next(id))
	}
	return nil
}
func (a *App) Close() {
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	<-a.cron.Stop().Done()
	a.wg.Wait()
}
func (a *App) Next(id string) time.Time { return a.cron.Entry(a.entries[id]).Next }
func (a *App) Trigger(source string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.Sources[source]; !ok {
		return "", os.ErrNotExist
	}
	if a.ctx.Err() != nil {
		return "", a.ctx.Err()
	}
	if a.blocked[source] {
		return "", errors.New("source requires restart recovery")
	}
	if id := a.active[source]; id != "" {
		return id, nil
	}
	r := model.Run{ID: catalog.ID(), Source: source, Status: "queued", Started: time.Now().UTC()}
	if e := a.Store.SaveRun(a.ctx, r); e != nil {
		return "", e
	}
	ctx, cancel := context.WithCancelCause(a.ctx)
	ctx, deadlineCancel := context.WithTimeout(ctx, a.Sources[source].Config.Timeout)
	control := &runControl{ctx: ctx, cancel: cancel}
	a.controls[r.ID] = control
	a.active[source] = r.ID
	slog.Info("collection queued", "source", source, "run", r.ID)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer deadlineCancel()
		defer cancel(nil)
		defer func() { a.mu.Lock(); delete(a.active, source); delete(a.controls, r.ID); a.mu.Unlock() }()
		a.perform(r, control)
	}()
	return r.ID, nil
}
func (a *App) perform(r model.Run, control *runControl) {
	ctx := control.ctx
	var phase atomic.Value
	phase.Store("等待执行")
	heartbeatDone := make(chan struct{})
	defer close(heartbeatDone)
	go func(source, run string, started time.Time) {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatDone:
				return
			case <-ticker.C:
				slog.Info("collection still active", "source", source, "run", run, "elapsed", time.Since(started), "phase", phase.Load())
			}
		}
	}(r.Source, r.ID, r.Started)
	var e error
	defer func() {
		if p := recover(); p != nil {
			e = fmt.Errorf("run panic: %v", p)
		}
		a.mu.Lock()
		control.sealed = true
		if r.Status != "succeeded" && ctx.Err() != nil {
			e = context.Cause(ctx)
		}
		a.mu.Unlock()
		if e != nil {
			r.Status = "failed"
			if errors.Is(ctx.Err(), context.Canceled) {
				r.Status = "interrupted"
			}
			r.Error = e.Error()
		}
		if r.Status != "succeeded" && r.Status != "no_change" {
			r.Message = ""
		}
		now := time.Now().UTC()
		r.Finished = &now
		if err := a.Store.SaveRun(context.Background(), r); err != nil {
			slog.Error("could not persist final run status", "source", r.Source, "run", r.ID)
		}
		level := slog.LevelInfo
		if e != nil {
			level = slog.LevelError
		}
		slog.Log(context.Background(), level, "collection finished", "source", r.Source, "run", r.ID, "status", r.Status, "duration", now.Sub(r.Started))
		if e != nil {
			slog.Error("collection failed; details available in authenticated UI", "source", r.Source, "run", r.ID)
		}
	}()
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	case <-ctx.Done():
		e = ctx.Err()
		return
	}
	stage := func(status string) error {
		r.Status = status
		phase.Store(status)
		slog.Info("collection stage", "source", r.Source, "run", r.ID, "stage", status)
		return a.Store.SaveRun(ctx, r)
	}
	if e = stage("running"); e != nil {
		return
	}
	// Only host-generated messages are logged here. Plugin progress may contain
	// arbitrary business data and retains its existing authenticated UI channel.
	progress := func(message string) {
		phase.Store(message)
		r.Progress = message
		if err := a.Store.SaveRun(ctx, r); err != nil && ctx.Err() == nil {
			slog.Warn("could not persist preparation progress", "source", r.Source, "run", r.ID)
		}
		slog.Info("collection preparation", "source", r.Source, "run", r.ID, "progress", message)
	}
	progress("正在读取上一版信息。")
	s := a.Sources[r.Source]
	var prev model.Revision
	prev, e = a.Store.Revision(ctx, r.Source, "latest")
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return
	}
	e = nil
	var previous string
	if prev.ID != "" {
		phase.Store("核对上一版记录")
		if e = a.confirmRevision(ctx, prev); e != nil {
			return
		}
		previous, e = a.current(ctx, prev, progress)
		if e != nil {
			return
		}
	}
	dir, err := os.MkdirTemp(filepath.Join(a.Config.DataDir, "staging"), "run-")
	if err != nil {
		e = err
		return
	}
	defer os.RemoveAll(dir)
	objects := filepath.Join(dir, "objects")
	if e = os.MkdirAll(objects, 0700); e != nil {
		return
	}
	inherited := rt.Previous{Entries: prev.Files, ArtifactEntries: prev.Artifacts}
	if previous != "" {
		inherited.Artifacts = filepath.Join(previous, "artifacts")
		inherited.Files = filepath.Join(previous, "files")
	}
	// Plugin progress is throttled like the host's own reporting. A plugin may
	// report per item, and persisting each one would turn a large collection
	// into thousands of database writes. The final status write carries the
	// last value, so nothing is lost by skipping intermediate saves.
	lastProgress := time.Time{}
	h := rt.NewHost(s.Config, s.Descriptor, objects, inherited, func(p string) {
		r.Progress = p
		if time.Since(lastProgress) < 5*time.Second {
			return
		}
		lastProgress = time.Now()
		_ = a.Store.SaveRun(ctx, r)
		slog.Debug("plugin progress updated", "source", r.Source, "run", r.ID)
	})
	defer h.Close()
	conf, _ := json.Marshal(s.Config.Config)
	in := wire.Input{ABI: 1, Source: r.Source, Run: r.ID, Config: conf, State: prev.State, PreviousRevision: prev.ID}
	progress("正在启动采集插件。")
	phase.Store("插件执行中")
	candidate, err := rt.Execute(ctx, s.Config, s.Wasm, in, h)
	if err != nil {
		e = err
		return
	}
	if candidate.Result.Status == "no_change" {
		r.Status = "no_change"
		r.Message = candidate.Result.Message
		return
	}
	if e = stage("validating"); e != nil {
		return
	}
	root := filepath.Join(dir, "tree")
	rev, err := build(ctx, root, previous, prev, candidate)
	if err != nil {
		e = err
		return
	}
	rev.ID = catalog.ID()
	rev.Source = r.Source
	rev.Run = r.ID
	rev.Parent = prev.ID
	rev.CreatedAt = time.Now().UTC()
	rev.Plugin = s.Descriptor
	rev.State = candidate.Result.State
	rev.Metadata = candidate.Result.Metadata
	rev.Tags = candidate.Result.Tags
	b, err := json.Marshal(rev)
	if err != nil {
		e = err
		return
	}
	if e = writeFile(filepath.Join(root, "revision.json"), b); e != nil {
		return
	}
	if e = a.beginPublication(control); e != nil {
		return
	}
	if e = stage("snapshotting"); e != nil {
		return
	}
	snap, err := a.Backend.Create(ctx, root, r.Source, rev.ID)
	if err != nil {
		a.mu.Lock()
		a.blocked[r.Source] = true
		a.mu.Unlock()
		e = err
		return
	}
	rev.Snapshot = snap.ID
	if e = stage("committing"); e != nil {
		a.block(r.Source)
		return
	}
	if e = a.Store.Commit(ctx, rev); e != nil {
		a.block(r.Source)
		return
	}
	r.Status = "succeeded"
	r.Message = candidate.Result.Message
	// Publication is already durable. Cache failure must not undo the commit.
	if err := a.installCurrent(ctx, root, rev); err != nil {
		slog.Warn("current cache promotion failed; next run will restore snapshot", "source", r.Source, "revision", rev.ID, "error", err)
	}
	slog.Info("revision committed", "source", r.Source, "run", r.ID, "revision", rev.ID, "files", len(rev.Files), "artifacts", len(rev.Artifacts))
}

// confirmRevision checks a catalog record against the copy sealed inside its
// snapshot, immediately before the record is used.
//
// The catalog is an index over immutable history, but nothing revisits a record
// once written: recovery only fills in revisions it lacks. A record that drifted
// — a management database restored from an older backup, a regression in the
// write path — would otherwise be inherited into the next revision and sealed
// into history itself, where it can no longer be corrected. Checking at the
// moment of use costs one small restore per run and keeps a wrong digest from
// ever being inherited.
func (a *App) confirmRevision(ctx context.Context, r model.Revision) error {
	if r.Snapshot == "" {
		return errors.New("revision has no snapshot to confirm against")
	}
	dir, e := os.MkdirTemp(filepath.Join(a.Config.DataDir, "staging"), "confirm-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "revision.json")
	if e = a.Backend.Restore(ctx, r.Snapshot, "revision.json", p); e != nil {
		return fmt.Errorf("could not read revision %s from its snapshot: %w", r.ID, e)
	}
	b, e := os.ReadFile(p)
	if e != nil {
		return e
	}
	var sealed model.Revision
	if e = json.Unmarshal(b, &sealed); e != nil {
		return e
	}
	// The snapshot identifier is recorded only in the catalog, so it is the one
	// field the sealed copy cannot carry.
	if sealed.ID != r.ID || sealed.Source != r.Source || sealed.Parent != r.Parent {
		return fmt.Errorf("catalog record for revision %s does not match its snapshot", r.ID)
	}
	if !bytes.Equal(sealed.State, r.State) {
		return fmt.Errorf("catalog state for revision %s does not match its snapshot", r.ID)
	}
	if !sameEntries(sealed.Files, r.Files) || !sameEntries(sealed.Artifacts, r.Artifacts) {
		return fmt.Errorf("catalog file digests for revision %s do not match its snapshot", r.ID)
	}
	return nil
}

func sameEntries(a, b []wire.Entry) bool {
	if len(a) != len(b) {
		return false
	}
	if slices.Equal(a, b) {
		return true
	}
	index := make(map[string]wire.Entry, len(a))
	for _, e := range a {
		index[e.Path] = e
	}
	for _, e := range b {
		if index[e.Path] != e {
			return false
		}
	}
	return true
}

func (a *App) block(id string) { a.mu.Lock(); a.blocked[id] = true; a.mu.Unlock() }
func writeFile(p string, b []byte) error {
	f, e := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	return ce
}
func copyFile(ctx context.Context, src, dst string, createdDirs map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(dst)
	if !createdDirs[dir] {
		if e := os.MkdirAll(dir, 0700); e != nil {
			return e
		}
		createdDirs[dir] = true
	}
	if e := os.Link(src, dst); e == nil {
		return nil
	}
	in, e := os.Open(src)
	if e != nil {
		return e
	}
	defer in.Close()
	out, e := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = io.Copy(out, fileutil.ContextReader{Context: ctx, Reader: in})
	ce := out.Close()
	if e != nil {
		return e
	}
	return ce
}
func Build(root, previous string, prev model.Revision, c rt.Candidate) (model.Revision, error) {
	return build(context.Background(), root, previous, prev, c)
}
func build(ctx context.Context, root, previous string, prev model.Revision, c rt.Candidate) (model.Revision, error) {
	var r model.Revision
	r.Files = []wire.Entry{}
	r.Artifacts = []wire.Entry{}
	r.Changes = []model.Change{}
	createdDirs := map[string]bool{}
	for _, dir := range []string{"files", "artifacts"} {
		full := filepath.Join(root, dir)
		if e := os.MkdirAll(full, 0700); e != nil {
			return r, e
		}
		createdDirs[full] = true
	}
	old := map[string]wire.Entry{}
	for _, f := range prev.Files {
		old[f.Path] = f
	}
	for p := range c.Deletes {
		if _, ok := old[p]; !ok {
			return r, fmt.Errorf("delete absent path %s", p)
		}
	}
	paths := map[string]string{}
	for p := range old {
		if !c.Deletes[p] {
			paths[p] = filepath.Join(previous, "files", filepath.FromSlash(p))
		}
	}
	for p, v := range c.Files {
		paths[p] = v
	}
	keys := make([]string, 0, len(paths))
	for p := range paths {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	for _, p := range keys {
		if !rt.SafePath(p) {
			return r, errors.New("invalid candidate path")
		}
		dst := filepath.Join(root, "files", filepath.FromSlash(p))
		if e := copyFile(ctx, paths[p], dst, createdDirs); e != nil {
			return r, e
		}
		entry, inherited := old[p]
		if _, replaced := c.Files[p]; replaced || !inherited {
			if staged, ok := c.FileEntries[p]; ok {
				st, e := os.Lstat(dst)
				if e != nil {
					return r, e
				}
				if !st.Mode().IsRegular() || st.Size() != staged.Size {
					return r, errors.New("staged file metadata mismatch")
				}
				entry = staged
			} else {
				var e error
				entry, e = rt.FileEntryContext(ctx, dst, p)
				if e != nil {
					return r, e
				}
			}
		} else {
			// Host-owned immutable files retain their committed digest. Check
			// metadata, not all file bytes, when inheriting a previous entry.
			st, e := os.Lstat(dst)
			if e != nil {
				return r, e
			}
			if !st.Mode().IsRegular() || st.Size() != entry.Size {
				return r, errors.New("inherited file metadata mismatch")
			}
		}
		r.Files = append(r.Files, entry)
		o, ok := old[p]
		if !ok {
			r.Changes = append(r.Changes, model.Change{Path: p, Kind: "added", After: entry.SHA256})
		} else if o.SHA256 != entry.SHA256 {
			r.Changes = append(r.Changes, model.Change{Path: p, Kind: "modified", Before: o.SHA256, After: entry.SHA256})
		}
	}
	for p := range c.Deletes {
		r.Changes = append(r.Changes, model.Change{Path: p, Kind: "deleted", Before: old[p].SHA256})
	}
	sort.Slice(r.Changes, func(i, j int) bool { return r.Changes[i].Path < r.Changes[j].Path })
	keys = nil
	for p := range c.Artifacts {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	for _, p := range keys {
		if !rt.SafePath(p) {
			return r, errors.New("invalid artifact path")
		}
		dst := filepath.Join(root, "artifacts", filepath.FromSlash(p))
		if e := copyFile(ctx, c.Artifacts[p], dst, createdDirs); e != nil {
			return r, e
		}
		var entry wire.Entry
		if staged, ok := c.ArtifactEntries[p]; ok {
			st, e := os.Lstat(dst)
			if e != nil {
				return r, e
			}
			if !st.Mode().IsRegular() || st.Size() != staged.Size {
				return r, errors.New("staged artifact metadata mismatch")
			}
			entry = staged
		} else {
			var e error
			entry, e = rt.FileEntryContext(ctx, dst, p)
			if e != nil {
				return r, e
			}
		}
		r.Artifacts = append(r.Artifacts, entry)
	}
	r.ArtifactChanges = diff(prev.Artifacts, r.Artifacts)
	return r, nil
}
func diff(old, new []wire.Entry) []model.Change {
	before := map[string]wire.Entry{}
	for _, f := range old {
		before[f.Path] = f
	}
	out := []model.Change{}
	for _, f := range new {
		b, ok := before[f.Path]
		if !ok {
			out = append(out, model.Change{Path: f.Path, Kind: "added", After: f.SHA256})
		} else if b.SHA256 != f.SHA256 {
			out = append(out, model.Change{Path: f.Path, Kind: "modified", Before: b.SHA256, After: f.SHA256})
		}
		delete(before, f.Path)
	}
	for _, f := range before {
		out = append(out, model.Change{Path: f.Path, Kind: "deleted", Before: f.SHA256})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
func verify(ctx context.Context, root string, r model.Revision, progress func(string)) error {
	total := len(r.Files) + len(r.Artifacts)
	completed := 0
	lastReport := time.Now()
	report := func() {
		progress(fmt.Sprintf("正在校验恢复后的文件：%d/%d。", completed, total))
		lastReport = time.Now()
	}
	report()
	for dir, entries := range map[string][]wire.Entry{"files": r.Files, "artifacts": r.Artifacts} {
		seen := map[string]bool{}
		for _, f := range entries {
			if !rt.SafePath(f.Path) || seen[f.Path] {
				return errors.New("invalid snapshot index")
			}
			seen[f.Path] = true
			p := filepath.Join(root, dir, filepath.FromSlash(f.Path))
			st, e := os.Lstat(p)
			if e != nil {
				return e
			}
			if !st.Mode().IsRegular() {
				return errors.New("nonregular snapshot entry")
			}
			got, e := rt.FileEntryContext(ctx, p, f.Path)
			if e != nil {
				return e
			}
			if got != f {
				return errors.New("snapshot content mismatch")
			}
			completed++
			if completed == total || time.Since(lastReport) >= 5*time.Second {
				report()
			}
		}
	}
	return nil
}

// lockCurrent only serializes cache work for the same source.
func (a *App) lockCurrent(ctx context.Context, source string) (func(), error) {
	a.mu.Lock()
	slot := a.cacheSlots[source]
	if slot == nil {
		slot = make(chan struct{}, 1)
		a.cacheSlots[source] = slot
	}
	a.mu.Unlock()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *App) Current(ctx context.Context, r model.Revision) (string, error) {
	return a.current(ctx, r, func(string) {})
}

func (a *App) current(ctx context.Context, r model.Revision, progress func(string)) (string, error) {
	progress("正在准备上一版文件树。")
	unlock, err := a.lockCurrent(ctx, r.Source)
	if err != nil {
		return "", err
	}
	defer unlock()
	dst := filepath.Join(a.Config.DataDir, "current", r.Source)
	if b, e := os.ReadFile(filepath.Join(dst, "revision.json")); e == nil {
		var cached struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(b, &cached) == nil && cached.ID == r.ID {
			// The cache is application-owned and was validated before installation.
			// Integrity scrubbing is not part of each collection check.
			progress("上一版文件树缓存可用，无需恢复。")
			return dst, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tmp, e := os.MkdirTemp(filepath.Join(a.Config.DataDir, "staging"), "restore-")
	if e != nil {
		return "", e
	}
	defer os.RemoveAll(tmp)
	tree := filepath.Join(tmp, "tree")
	progress(fmt.Sprintf("正在从 Kopia 恢复上一版文件树（共 %d 个文件）；恢复完成后将进行校验。", len(r.Files)+len(r.Artifacts)))
	if e = a.Backend.Restore(ctx, r.Snapshot, "", tree); e != nil {
		return "", e
	}
	if e = verify(ctx, tree, r, progress); e != nil {
		return "", e
	}
	progress("校验完成，正在安装上一版文件树缓存。")
	if e = replaceCurrent(tree, dst); e != nil {
		return "", e
	}
	progress("上一版文件树已就绪。")
	return dst, nil
}

func (a *App) installCurrent(ctx context.Context, tree string, r model.Revision) error {
	unlock, err := a.lockCurrent(ctx, r.Source)
	if err != nil {
		return err
	}
	defer unlock()
	return replaceCurrent(tree, filepath.Join(a.Config.DataDir, "current", r.Source))
}

// A crash between removal and rename leaves a cache miss, recovered from the
// committed snapshot. The candidate is never installed before catalog commit.
func replaceCurrent(tree, dst string) error {
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	return os.Rename(tree, dst)
}

func (a *App) Recover(ctx context.Context) error {
	slog.Info("history recovery started")
	snaps, e := a.Backend.List(ctx)
	if e != nil {
		return e
	}
	pending := map[string]model.Revision{}
	for _, s := range snaps {
		if !s.Complete() || s.Tags["app"] != "manager-v1" {
			continue
		}
		src, id := s.Tags["source"], s.Tags["revision"]
		if !config.ValidID(src) || !config.ValidID(id) {
			return errors.New("invalid snapshot identity")
		}
		exists, e := a.Store.HasRevision(ctx, src, id)
		if e != nil {
			return e
		}
		if exists {
			continue
		}
		dir, e := os.MkdirTemp(filepath.Join(a.Config.DataDir, "staging"), "recover-")
		if e != nil {
			return e
		}
		p := filepath.Join(dir, "revision.json")
		e = a.Backend.Restore(ctx, s.ID, "revision.json", p)
		if e != nil {
			os.RemoveAll(dir)
			return e
		}
		b, e := os.ReadFile(p)
		os.RemoveAll(dir)
		if e != nil {
			return e
		}
		var r model.Revision
		if e = json.Unmarshal(b, &r); e != nil {
			return e
		}
		if r.ID != id || r.Source != src {
			return errors.New("snapshot identity mismatch")
		}
		r.Snapshot = s.ID
		if existing, ok := pending[id]; ok && existing.Snapshot != s.ID {
			return errors.New("duplicate snapshot revision identity")
		}
		pending[id] = r
	}
	recovered := len(pending)
	for len(pending) > 0 {
		advanced := false
		for id, r := range pending {
			head, e := a.Store.Head(ctx, r.Source)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if head != r.Parent {
				continue
			}
			if e = a.Store.Commit(ctx, r); e != nil {
				return e
			}
			delete(pending, id)
			advanced = true
		}
		if !advanced {
			return errors.New("snapshot history has a gap or fork")
		}
	}
	slog.Info("history recovery completed", "recovered_revisions", recovered)
	return nil
}
