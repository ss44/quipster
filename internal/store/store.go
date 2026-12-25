// Package store provides the SQLite-backed persistence layer for Quipster:
// media files, subtitle tracks and cues, dialog chunks, scan progress, the
// byte-bounded cache, queue jobs, and key/value settings.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	// blank import: register the pure-Go SQLite driver.
	_ "modernc.org/sqlite"
)

// Store wraps the SQLite database and provides all persistence operations for
// media files, jobs, subtitles, chunks, cache entries, and settings.
type Store struct {
	db      *sql.DB
	writeDB *sql.DB
}

// busyTimeoutMS bounds how long a writer waits for SQLite's single writer
// slot. Subtitle writes are batched, but a large media can still hold the lock
// for several seconds while other workers wait.
const busyTimeoutMS = 30000

// walSizeLimitBytes bounds the WAL after a checkpoint. SQLite does not shrink
// the WAL by default, so a one-off bulk scan or probe burst can leave a
// multi-gigabyte sidecar that slows startup, recovery, and backups.
const walSizeLimitBytes = 256 << 20

// dsn builds the SQLite connection string used by every pooled connection. It
// enables WAL journaling, foreign keys, a busy timeout, a bounded WAL size,
// and immediate transactions so concurrent readers work alongside serialized
// writers.
func dsn(path string) string {
	return fmt.Sprintf("file:%s?_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(%d)&_txlock=immediate", path, busyTimeoutMS, walSizeLimitBytes)
}

// Open opens (and migrates) the SQLite database at the given path. The DSN
// enables WAL journaling, foreign keys, a busy timeout, and immediate
// transactions so concurrent readers work alongside serialized writers.
func Open(path string) (*Store, error) {
	writeDB, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	if pingErr := writeDB.Ping(); pingErr != nil {
		return nil, errors.Join(pingErr, writeDB.Close())
	}
	s := &Store{db: writeDB, writeDB: writeDB}
	if migrateErr := s.migrate(); migrateErr != nil {
		return nil, errors.Join(migrateErr, writeDB.Close())
	}
	if path == ":memory:" {
		return s, nil
	}
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, errors.Join(err, writeDB.Close())
	}
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(16)
	if err := db.Ping(); err != nil {
		return nil, errors.Join(err, db.Close(), writeDB.Close())
	}
	s.db = db
	return s, nil
}

// Close closes the underlying database connection pool.
func (s *Store) Close() error {
	if s.db == s.writeDB {
		return s.db.Close()
	}
	return errors.Join(s.db.Close(), s.writeDB.Close())
}

// DB exposes the underlying connection pool for callers that need raw access.
func (s *Store) DB() *sql.DB { return s.writeDB }

// closeRows closes query rows after iteration, logging a non-nil close error
// since row data has already been consumed and the caller reports its own
// iteration/scan errors.
func closeRows(rows *sql.Rows) {
	if err := rows.Close(); err != nil {
		log.Printf("store: close rows: %v", err)
	}
}

// rollbackTx rolls back a transaction, tolerating the expected ErrTxDone
// sentinel that follows a successful Commit and logging any other failure.
func rollbackTx(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		log.Printf("store: tx rollback: %v", err)
	}
}

func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS media_files (
			id INTEGER PRIMARY KEY,
			path TEXT NOT NULL UNIQUE,
			container TEXT NOT NULL DEFAULT '',
			size_bytes INTEGER NOT NULL DEFAULT 0,
			duration_sec REAL NOT NULL DEFAULT 0,
			width INTEGER NOT NULL DEFAULT 0,
			height INTEGER NOT NULL DEFAULT 0,
			video_codec TEXT NOT NULL DEFAULT '',
			audio_codec TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			year INTEGER NOT NULL DEFAULT 0,
			show_title TEXT NOT NULL DEFAULT '',
			season INTEGER NOT NULL DEFAULT 0,
			episode INTEGER NOT NULL DEFAULT 0,
			mtime INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','indexed','no_subs','error')),
			error TEXT NOT NULL DEFAULT '',
			added_at INTEGER NOT NULL DEFAULT 0,
			start_time REAL NOT NULL DEFAULT 0,
			ever_indexed INTEGER NOT NULL DEFAULT 0,
			audio_stream_index INTEGER NOT NULL DEFAULT 0,
			audio_lang TEXT NOT NULL DEFAULT '',
			optimization_flags TEXT NOT NULL DEFAULT '',
			optimization_checked INTEGER NOT NULL DEFAULT 0,
			archived INTEGER NOT NULL DEFAULT 0,
			archived_at INTEGER NOT NULL DEFAULT 0,
			missing_at INTEGER NOT NULL DEFAULT 0,
			deindexed INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_media_status ON media_files(status)`,
		`CREATE TABLE IF NOT EXISTS subtitle_tracks (
			id INTEGER PRIMARY KEY,
			media_file_id INTEGER NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
			source TEXT NOT NULL,
			lang TEXT NOT NULL DEFAULT '',
			stream_index INTEGER NOT NULL DEFAULT 0,
			extracted_path TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_subtitle_tracks_media ON subtitle_tracks(media_file_id)`,
		`CREATE TABLE IF NOT EXISTS chunks (
			id INTEGER PRIMARY KEY,
			media_file_id INTEGER NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
			start_cue_idx INTEGER NOT NULL,
			end_cue_idx INTEGER NOT NULL,
			text TEXT NOT NULL DEFAULT '',
			indexed_at INTEGER NOT NULL DEFAULT 0,
			UNIQUE(media_file_id, start_cue_idx)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_indexed ON chunks(indexed_at, media_file_id)`,
		// CleanSubtitles and ReplaceChunks delete chunks by media_file_id.
		// Without this index those deletes scan the whole chunks table while
		// holding the single writer lock, starving every claim and heartbeat.
		`CREATE INDEX IF NOT EXISTS idx_chunks_media ON chunks(media_file_id)`,
		`CREATE TABLE IF NOT EXISTS cues (
			id INTEGER PRIMARY KEY,
			media_file_id INTEGER NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
			track_id INTEGER NOT NULL REFERENCES subtitle_tracks(id) ON DELETE CASCADE,
			idx INTEGER NOT NULL,
			start_sec REAL NOT NULL,
			end_sec REAL NOT NULL,
			text TEXT NOT NULL DEFAULT '',
			chunk_id INTEGER REFERENCES chunks(id) ON DELETE SET NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cues_media_start ON cues(media_file_id, start_sec)`,
		// The chunk relink in ReplaceChunks filters cues by idx ranges; without
		// this index each per-chunk UPDATE scans every cue of the media file
		// inside one write transaction, starving all other writers (job and
		// node claims, heartbeats) until they exhaust the busy timeout.
		`CREATE INDEX IF NOT EXISTS idx_cues_media_idx ON cues(media_file_id, idx)`,
		`CREATE INDEX IF NOT EXISTS idx_cues_chunk ON cues(chunk_id)`,
		`CREATE TABLE IF NOT EXISTS jobs (
			id INTEGER PRIMARY KEY,
			type TEXT NOT NULL,
			payload TEXT NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'queued' CHECK(status IN ('queued','running','done','error')),
			priority INTEGER NOT NULL DEFAULT 0,
			attempts INTEGER NOT NULL DEFAULT 0,
			worker_id TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			progress REAL NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			started_at INTEGER NOT NULL DEFAULT 0,
			finished_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_claim ON jobs(status, priority DESC, id)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_type_status_finished ON jobs(type, status, finished_at)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_dedupe ON jobs(type, payload, status)`,
		// Diagnostics fetch a bounded recent time range across all job types.
		// The type-leading index cannot seek that range, and idx_jobs_claim
		// scans/sorts every completed job. Keep active claims/heartbeats out
		// of this index; status leads so SQLite chooses it without ANALYZE.
		`CREATE INDEX IF NOT EXISTS idx_jobs_done_finished ON jobs(status, finished_at) WHERE status='done'`,
		`CREATE TABLE IF NOT EXISTS scans (
			id INTEGER PRIMARY KEY,
			root_path TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'running',
			files_seen INTEGER NOT NULL DEFAULT 0,
			files_done INTEGER NOT NULL DEFAULT 0,
			started_at INTEGER NOT NULL DEFAULT 0,
			finished_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_scans_status ON scans(status, id)`,
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS cache_entries (
			cache_key TEXT PRIMARY KEY,
			path TEXT NOT NULL,
			kind TEXT NOT NULL,
			bytes INTEGER NOT NULL DEFAULT 0,
			last_access INTEGER NOT NULL DEFAULT 0,
			hits INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS nodes (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			fingerprint TEXT NOT NULL UNIQUE,
			secret TEXT NOT NULL DEFAULT '',
			token TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','revoked')),
			version TEXT NOT NULL DEFAULT '',
			last_seen INTEGER NOT NULL DEFAULT 0,
			jobs_done INTEGER NOT NULL DEFAULT 0,
			jobs_failed INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_nodes_status ON nodes(status)`,
		// Track replacement invalidates its derived observations. Never reuse a
		// pass ID, even if a reprobe reuses every SQLite cue and track ID.
		`CREATE TABLE IF NOT EXISTS reaction_passes (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            track_id INTEGER NOT NULL REFERENCES subtitle_tracks(id) ON DELETE CASCADE,
            stage TEXT NOT NULL, profile TEXT NOT NULL,
            next_idx INTEGER NOT NULL DEFAULT 0, done INTEGER NOT NULL DEFAULT 0,
            retry_at INTEGER NOT NULL DEFAULT 0,
            UNIQUE(track_id,stage)
        )`,
		`CREATE TABLE IF NOT EXISTS reactions (
            pass_id INTEGER NOT NULL REFERENCES reaction_passes(id) ON DELETE CASCADE,
            idx INTEGER NOT NULL, tag TEXT NOT NULL, source TEXT NOT NULL,
            PRIMARY KEY(pass_id,idx,tag)
        )`,
		`CREATE INDEX IF NOT EXISTS idx_reactions_tag ON reactions(tag,pass_id,idx)`,
		`CREATE TABLE IF NOT EXISTS edit_records (
            owner TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL,
            data TEXT NOT NULL, updated INTEGER NOT NULL,
            PRIMARY KEY(owner,kind,name)
        )`,
		`CREATE INDEX IF NOT EXISTS idx_edit_recent ON edit_records(owner,kind,updated DESC)`,
		`CREATE TABLE IF NOT EXISTS edit_shots (
            owner TEXT NOT NULL, media_id INTEGER NOT NULL, mtime INTEGER NOT NULL,
            start_ms INTEGER NOT NULL, end_ms INTEGER NOT NULL, tags TEXT NOT NULL,
            PRIMARY KEY(owner, media_id, start_ms)
        )`,
	}
	for _, stmt := range stmts {
		if _, err := s.writeDB.Exec(stmt); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	migrations := []struct{ name, ddl string }{
		{"ever_indexed", "INTEGER NOT NULL DEFAULT 0"},
		{"audio_stream_index", "INTEGER NOT NULL DEFAULT 0"},
		{"audio_lang", "TEXT NOT NULL DEFAULT ''"},
		{"optimization_flags", "TEXT NOT NULL DEFAULT ''"},
		{"optimization_checked", "INTEGER NOT NULL DEFAULT 0"},
		{"archived", "INTEGER NOT NULL DEFAULT 0"},
		{"archived_at", "INTEGER NOT NULL DEFAULT 0"},
		{"missing_at", "INTEGER NOT NULL DEFAULT 0"},
		{"deindexed", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, m := range migrations {
		var n int
		if err := s.writeDB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('media_files') WHERE name=?`, m.name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := s.writeDB.Exec(`ALTER TABLE media_files ADD COLUMN ` + m.name + ` ` + m.ddl); err != nil {
				return fmt.Errorf("migrate %s: %w", m.name, err)
			}
		}
	}
	// The archive index references columns that only exist after the ALTER
	// pass above on databases created before archival existed, so it must be
	// created here rather than in the table-statement list.
	if _, err := s.writeDB.Exec(`CREATE INDEX IF NOT EXISTS idx_media_archived ON media_files(archived, deindexed, missing_at)`); err != nil {
		return fmt.Errorf("migrate idx_media_archived: %w", err)
	}
	return nil
}

func nowMillis() int64 { return time.Now().UnixMilli() }
