package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cca2878/crawlbox/internal/model"
	"github.com/klauspost/compress/zstd"
)

// SchemaVersion is the catalog format this build reads and writes. It is
// stored in PRAGMA user_version; a catalog in any other format is refused.
//
// Format 1 stores each revision body as zstd-compressed JSON and keeps the
// revision's run ID in its own column.
const SchemaVersion = 1

// maxRevisionBytes bounds a decompressed revision body.
const maxRevisionBytes = 1 << 30

// MigrateCommand is how an operator converts a catalog to SchemaVersion.
const MigrateCommand = "manager migrate-catalog [data-dir]"

// FormatError reports a catalog whose format this build does not use.
type FormatError struct {
	Path  string
	Found int
}

func (e *FormatError) Error() string {
	if e.Found < SchemaVersion {
		return fmt.Sprintf("catalog %s uses format %d; this version requires format %d. Stop the manager and run %q with the same data directory (Compose: docker compose run --rm --no-deps manager migrate-catalog). The catalog is backed up before it is converted", e.Path, e.Found, SchemaVersion, MigrateCommand)
	}
	return fmt.Sprintf("catalog %s uses format %d, newer than format %d supported by this version; run the version that wrote it, or restore the backup taken when it was converted", e.Path, e.Found, SchemaVersion)
}

// The revisions DDL is shared with migration, so a converted catalog has the
// same schema as a new one.
const (
	revisionsTable = `CREATE TABLE revisions(id TEXT PRIMARY KEY, source TEXT NOT NULL, parent TEXT NOT NULL, created TEXT NOT NULL, snapshot TEXT NOT NULL, run TEXT NOT NULL, body BLOB NOT NULL)`
	revisionsIndex = `CREATE INDEX revisions_source ON revisions(source,created)`
)

const schema = `CREATE TABLE sources(id TEXT PRIMARY KEY, identity TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0);
 ` + revisionsTable + `;
 ` + revisionsIndex + `;
 CREATE TABLE heads(source TEXT PRIMARY KEY, revision TEXT NOT NULL);
 CREATE TABLE runs(id TEXT PRIMARY KEY, body TEXT NOT NULL);
 CREATE TABLE settings(key TEXT PRIMARY KEY, value INTEGER NOT NULL);
 CREATE TABLE tokens(id TEXT PRIMARY KEY, digest BLOB NOT NULL, body TEXT NOT NULL);`

var (
	encoder, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression))
	decoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(maxRevisionBytes))
)

func compressBody(b []byte) []byte { return encoder.EncodeAll(b, make([]byte, 0, len(b)/3)) }

func encodeRevision(r model.Revision) ([]byte, error) {
	b, e := json.Marshal(r)
	if e != nil {
		return nil, e
	}
	return compressBody(b), nil
}

func decodeRevision(b []byte) (model.Revision, error) {
	var r model.Revision
	raw, e := decoder.DecodeAll(b, nil)
	if e != nil {
		return r, fmt.Errorf("revision body: %w", e)
	}
	e = json.Unmarshal(raw, &r)
	return r, e
}

// compressVerified compresses a stored body and proves it reads back unchanged.
func compressVerified(b []byte) ([]byte, error) {
	c := compressBody(b)
	back, e := decoder.DecodeAll(c, nil)
	if e != nil {
		return nil, e
	}
	if !bytes.Equal(back, b) {
		return nil, errors.New("compressed body does not read back unchanged")
	}
	return c, nil
}
