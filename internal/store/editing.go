package store

import (
	"context"
	"crypto/rand"
	"time"
)

// SaveEdit stores a private selection or job manifest. A bounded recent history
// keeps repeated tool calls from accumulating unbounded batches per token.
func (s *Store) SaveEdit(owner, kind, name, data string) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer rollbackTx(tx)
	_, err = tx.Exec(`INSERT INTO edit_records(owner,kind,name,data,updated) VALUES (?,?,?,?,?)
    ON CONFLICT(owner,kind,name) DO UPDATE SET data=excluded.data,updated=excluded.updated`, owner, kind, name, data, time.Now().UnixNano())
	if err != nil {
		return err
	}
	if kind == "batch" {
		if _, err = tx.Exec(`DELETE FROM edit_records WHERE rowid IN (SELECT rowid FROM edit_records WHERE owner=? AND kind=? ORDER BY updated DESC LIMIT 20 OFFSET 100)`, owner, kind); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoadEdit looks up one edit only within its owner's namespace.
func (s *Store) LoadEdit(owner, kind, name string) (string, error) {
	var data string
	err := s.db.QueryRow(`SELECT data FROM edit_records WHERE owner=? AND kind=? AND name=?`, owner, kind, name).Scan(&data)
	return data, err
}

// EditNames lists recent private records without their payloads.
func (s *Store) EditNames(owner, kind string, offset int) ([]string, error) {
	rows, err := s.db.Query(`SELECT name FROM edit_records WHERE owner=? AND kind=? ORDER BY updated DESC LIMIT 50 OFFSET ?`, owner, kind, offset)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// Shot records a detected interval with visual descriptors and optional client tags.
type Shot struct {
	Tags                    string
	MediaID, StartMs, EndMs int64
}

// IndexShots replaces only starts in the analyzed window. A single bounded
// transaction publishes all new boundaries after FFmpeg has finished.
func (s *Store) IndexShots(ctx context.Context, owner string, id, mtime, start, end int64, shots []Shot) error {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackTx(tx)
	if _, err = tx.ExecContext(ctx, `DELETE FROM edit_shots WHERE owner=? AND media_id=? AND start_ms>=? AND start_ms<?`, owner, id, start, end); err != nil {
		return err
	}
	for _, sh := range shots {
		if _, err = tx.ExecContext(ctx, `INSERT INTO edit_shots(owner,media_id,mtime,start_ms,end_ms,tags) VALUES(?,?,?,?,?,?)`, owner, id, mtime, sh.StartMs, sh.EndMs, sh.Tags); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SearchShots excludes archived and changed media even if a previous analysis remains.
func (s *Store) SearchShots(ctx context.Context, owner string, id int64, query string, limit int, reactions bool) ([]Shot, error) {
	sql := `SELECT s.media_id,s.start_ms,s.end_ms,s.tags FROM edit_shots s JOIN media_files m ON m.id=s.media_id
        WHERE s.owner=? AND m.archived=0 AND m.mtime=s.mtime AND instr(lower(s.tags),lower(?))>0`
	args := []any{owner, query}
	if reactions {
		sql += " AND (instr(lower(s.tags),'reaction')>0 OR instr(s.tags,'no-cues')>0)"
	}
	if id > 0 {
		sql += " AND s.media_id=?"
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, sql+" ORDER BY s.media_id,s.start_ms LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	out := []Shot{}
	for rows.Next() {
		var sh Shot
		if err := rows.Scan(&sh.MediaID, &sh.StartMs, &sh.EndMs, &sh.Tags); err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// ClipJob reads a single render without the media and subtitle counts used by
// the admin job list. Polling a montage should cost one keyed read per job.
func (s *Store) ClipJob(id int64) (*Job, error) {
	return scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=? AND type='clip'`, id))
}

// EditSigningKey shares one private signing key among HTTP and stdio processes
// on the same database. Concurrent first starts agree on the inserted value.
func (s *Store) EditSigningKey() (string, error) {
	const name = "edit_asset_signing_key"
	if value, ok, err := s.GetSetting(name); err != nil || ok {
		return value, err
	}
	if _, err := s.writeDB.Exec(`INSERT INTO settings(key,value) VALUES (?,?) ON CONFLICT(key) DO NOTHING`, name, rand.Text()); err != nil {
		return "", err
	}
	key, _, err := s.GetSetting(name)
	return key, err
}
