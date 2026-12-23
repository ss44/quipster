package store

import (
	"database/sql"
)

// SubtitleTrack describes one subtitle track (sidecar or embedded) attached
// to a media file.
type SubtitleTrack struct {
	Source        string `json:"source"`
	Lang          string `json:"lang"`
	ExtractedPath string `json:"extractedPath"`
	ID            int64  `json:"id"`
	MediaFileID   int64  `json:"mediaFileId"`
	StreamIndex   int    `json:"streamIndex"`
}

// ReplaceTrack swaps the subtitle track row for a media file and returns the
// new track id.
func (s *Store) ReplaceTrack(mediaFileID int64, t *SubtitleTrack) (int64, error) {
	if _, err := s.writeDB.Exec(`DELETE FROM subtitle_tracks WHERE media_file_id=?`, mediaFileID); err != nil {
		return 0, err
	}
	res, err := s.writeDB.Exec(`INSERT INTO subtitle_tracks (media_file_id, source, lang, stream_index, extracted_path) VALUES (?,?,?,?,?)`,
		mediaFileID, t.Source, t.Lang, t.StreamIndex, t.ExtractedPath)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// TracksForMedia lists subtitle tracks attached to a media file.
func (s *Store) TracksForMedia(mediaFileID int64) ([]SubtitleTrack, error) {
	rows, err := s.db.Query(`SELECT id, media_file_id, source, lang, stream_index, extracted_path FROM subtitle_tracks WHERE media_file_id=?`, mediaFileID)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []SubtitleTrack
	for rows.Next() {
		var t SubtitleTrack
		if err := rows.Scan(&t.ID, &t.MediaFileID, &t.Source, &t.Lang, &t.StreamIndex, &t.ExtractedPath); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Cue is a single timed subtitle line for a media file.
type Cue struct {
	Text        string  `json:"text"`
	ID          int64   `json:"id"`
	MediaFileID int64   `json:"mediaFileId"`
	TrackID     int64   `json:"trackId"`
	Idx         int     `json:"idx"`
	StartSec    float64 `json:"startSec"`
	EndSec      float64 `json:"endSec"`
	ChunkID     int64   `json:"chunkId"`
}

// cueWriteBatchSize bounds each cue insert transaction. A single media with
// tens of thousands of cues can otherwise hold SQLite's writer lock long
// enough to starve probe/index/node claims; batches release it between commits.
const cueWriteBatchSize = 2000

// ReplaceCues swaps the cue set for a media file. Large cue sets are written
// in bounded batches so the writer lock is released between commits. A partial
// failure is safe: the probe job retries and replaces the whole set.
func (s *Store) ReplaceCues(mediaFileID, trackID int64, cues []Cue) error {
	if _, err := s.writeDB.Exec(`DELETE FROM cues WHERE media_file_id=?`, mediaFileID); err != nil {
		return err
	}
	for start := 0; start < len(cues); start += cueWriteBatchSize {
		end := min(start+cueWriteBatchSize, len(cues))
		if err := s.insertCueBatch(mediaFileID, trackID, cues[start:end]); err != nil {
			return err
		}
	}
	return nil
}

// insertCueBatch writes one bounded batch in its own transaction.
func (s *Store) insertCueBatch(mediaFileID, trackID int64, cues []Cue) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer rollbackTx(tx)
	stmt, err := tx.Prepare(`INSERT INTO cues (media_file_id, track_id, idx, start_sec, end_sec, text) VALUES (?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	for _, c := range cues {
		if _, err := stmt.Exec(mediaFileID, trackID, c.Idx, c.StartSec, c.EndSec, c.Text); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CueCount returns the number of cues stored for a media file.
func (s *Store) CueCount(mediaFileID int64) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COUNT(*) FROM cues WHERE media_file_id=?`, mediaFileID).Scan(&n)
	return n, err
}

// CleanSubtitles removes tracks, cues and chunks for a media file in one transaction.
func (s *Store) CleanSubtitles(mediaFileID int64) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer rollbackTx(tx)
	if _, err := tx.Exec(`DELETE FROM cues WHERE media_file_id=?`, mediaFileID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM chunks WHERE media_file_id=?`, mediaFileID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM subtitle_tracks WHERE media_file_id=?`, mediaFileID); err != nil {
		return err
	}
	return tx.Commit()
}

// CuesInRange returns cues with idx between start and end inclusive, plus one
// neighboring cue on each side for display context.
func (s *Store) CuesInRange(mediaFileID int64, startIdx, endIdx int) (span, before, after []Cue, err error) {
	rows, err := s.db.Query(`SELECT id, media_file_id, track_id, idx, start_sec, end_sec, text, COALESCE(chunk_id,0) FROM cues
		WHERE media_file_id=? AND idx BETWEEN ? AND ? ORDER BY idx`, mediaFileID, startIdx, endIdx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer closeRows(rows)
	for rows.Next() {
		var c Cue
		if scanErr := rows.Scan(&c.ID, &c.MediaFileID, &c.TrackID, &c.Idx, &c.StartSec, &c.EndSec, &c.Text, &c.ChunkID); scanErr != nil {
			return nil, nil, nil, scanErr
		}
		span = append(span, c)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, nil, nil, rowsErr
	}
	before, err = s.cueAtIdx(mediaFileID, startIdx-1)
	if err != nil {
		return nil, nil, nil, err
	}
	after, err = s.cueAtIdx(mediaFileID, endIdx+1)
	return span, before, after, err
}

// CuesAround returns the cues spanning [startIdx, endIdx] plus up to context
// cues on each side, in chronological order within each slice. It generalizes
// CuesInRange, which is the context=1 special case kept for the REST chunks
// endpoint.
func (s *Store) CuesAround(mediaFileID int64, startIdx, endIdx, context int) (span, before, after []Cue, err error) {
	rows, err := s.db.Query(`SELECT id, media_file_id, track_id, idx, start_sec, end_sec, text, COALESCE(chunk_id,0) FROM cues
		WHERE media_file_id=? AND idx BETWEEN ? AND ? ORDER BY idx`, mediaFileID, startIdx, endIdx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer closeRows(rows)
	for rows.Next() {
		var c Cue
		if scanErr := rows.Scan(&c.ID, &c.MediaFileID, &c.TrackID, &c.Idx, &c.StartSec, &c.EndSec, &c.Text, &c.ChunkID); scanErr != nil {
			return nil, nil, nil, scanErr
		}
		span = append(span, c)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, nil, nil, rowsErr
	}
	if before, err = s.cuesNear(mediaFileID, startIdx, -1, context); err != nil {
		return nil, nil, nil, err
	}
	if after, err = s.cuesNear(mediaFileID, endIdx, 1, context); err != nil {
		return nil, nil, nil, err
	}
	return span, before, after, nil
}

// cuesNear collects up to n cues adjacent to an index boundary. Direction -1
// walks backwards from idx-1 and returns the result in ascending index order;
// direction +1 walks forward from idx+1.
func (s *Store) cuesNear(mediaFileID int64, idx, direction, n int) ([]Cue, error) {
	if n <= 0 {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT id, media_file_id, track_id, idx, start_sec, end_sec, text, COALESCE(chunk_id,0) FROM cues
		WHERE media_file_id=? AND idx BETWEEN ? AND ? ORDER BY idx`, mediaFileID,
		min(idx+direction, idx+direction*n), max(idx+direction, idx+direction*n))
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []Cue
	for rows.Next() {
		var c Cue
		if scanErr := rows.Scan(&c.ID, &c.MediaFileID, &c.TrackID, &c.Idx, &c.StartSec, &c.EndSec, &c.Text, &c.ChunkID); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) cueAtIdx(mediaFileID int64, idx int) ([]Cue, error) {
	row := s.db.QueryRow(`SELECT id, media_file_id, track_id, idx, start_sec, end_sec, text, COALESCE(chunk_id,0) FROM cues
		WHERE media_file_id=? AND idx=?`, mediaFileID, idx)
	var c Cue
	err := row.Scan(&c.ID, &c.MediaFileID, &c.TrackID, &c.Idx, &c.StartSec, &c.EndSec, &c.Text, &c.ChunkID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []Cue{c}, nil
}

// CuesBetween returns cues for a media file that overlap [startSec, endSec],
// ordered by cue index. A small epsilon avoids bleeding adjacent cues whose
// timestamps touch the clip boundaries after millisecond rounding.
func (s *Store) CuesBetween(mediaFileID int64, startSec, endSec float64) ([]Cue, error) {
	return s.CueWindow(mediaFileID, startSec, endSec, -1)
}

// CueWindow limits materialization of dense subtitle tracks for interactive clients.
func (s *Store) CueWindow(mediaFileID int64, startSec, endSec float64, limit int) ([]Cue, error) {
	const eps = 0.005
	lo, hi := startSec, endSec
	if hi-lo > 4*eps {
		lo += eps
		hi -= eps
	}
	rows, err := s.db.Query(`SELECT id, media_file_id, track_id, idx, start_sec, end_sec, text, COALESCE(chunk_id,0) FROM cues
		WHERE media_file_id=? AND start_sec < ? AND end_sec > ? ORDER BY idx LIMIT ?`, mediaFileID, hi, lo, limit)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var out []Cue
	for rows.Next() {
		var c Cue
		if scanErr := rows.Scan(&c.ID, &c.MediaFileID, &c.TrackID, &c.Idx, &c.StartSec, &c.EndSec, &c.Text, &c.ChunkID); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
