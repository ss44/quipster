package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Reaction records the strongest evidence for a tag at one cue in a pass.
type Reaction struct {
	Tag, Source string
	Idx         int
}

// ReactionTask identifies an analysis stage without putting transcript text,
// model configuration or file paths into the job queue.
type ReactionTask struct {
	Stage   string `json:"stage"`
	MediaID int64  `json:"mediaId"`
}

// PendingReactions walks media by ID, skipping completed profiles. Select
// only one stage per title so vision can use transcript discoveries.
func (s *Store) PendingReactions(ctx context.Context, after int64, rules, text, vision string) ([]ReactionTask, error) {
	// Keep the linked-cue probe inside the first CASE arm. A top-level
	// EXISTS makes SQLite visit the cues index for every completed title
	// on every idle poll, before it even checks the pass cursors.
	rows, err := s.db.QueryContext(ctx, `WITH work AS (
		  SELECT m.id, CASE
		    WHEN r.id IS NULL OR r.profile<>?1 THEN
		      CASE WHEN EXISTS (SELECT 1 FROM cues q WHERE q.media_file_id=m.id AND q.chunk_id IS NOT NULL)
		           THEN 'rules' END
		    WHEN r.done=0 THEN CASE WHEN r.retry_at<=?4 THEN 'rules' END
		    WHEN ?2<>'' AND (a.id IS NULL OR a.profile<>?2) THEN 'text'
		    WHEN ?2<>'' AND a.done=0 THEN CASE WHEN a.retry_at<=?4 THEN 'text' END
		    WHEN ?3<>'' AND (v.id IS NULL OR v.profile<>?3 OR (v.done=0 AND v.retry_at<=?4)) THEN 'vision'
		  END AS stage
		  FROM media_files m JOIN subtitle_tracks t ON t.media_file_id=m.id
		  LEFT JOIN reaction_passes r ON r.track_id=t.id AND r.stage='rules'
		  LEFT JOIN reaction_passes a ON a.track_id=t.id AND a.stage='text'
		  LEFT JOIN reaction_passes v ON v.track_id=t.id AND v.stage='vision'
		  WHERE m.id>?5 AND m.archived=0 AND m.status='indexed'
		)
		SELECT id,stage FROM work WHERE stage IS NOT NULL ORDER BY id LIMIT 64`, rules, text, vision, nowMillis(), after)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var tasks []ReactionTask
	for rows.Next() {
		var t ReactionTask
		if err := rows.Scan(&t.MediaID, &t.Stage); err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// ReactionPass is a resumable cursor over one track and model profile.
type ReactionPass struct {
	ID, MediaID int64
	Duration    float64
	Next, Last  int
}

// BeginReactionPass resumes after a retry or replaces obsolete model output.
func (s *Store) BeginReactionPass(ctx context.Context, task ReactionTask, profile string) (*ReactionPass, error) {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer rollbackTx(tx)
	p := ReactionPass{MediaID: task.MediaID}
	var track int64
	// During reprobe the previous indexed status can outlive its track.
	// Chunk linking only starts after the entire new cue set is stored.
	err = tx.QueryRowContext(ctx, `SELECT t.id,m.duration_sec
		FROM media_files m JOIN subtitle_tracks t ON t.media_file_id=m.id
		WHERE m.id=? AND m.archived=0 AND m.status='indexed'
		AND EXISTS (SELECT 1 FROM cues WHERE media_file_id=m.id AND track_id=t.id AND chunk_id IS NOT NULL)
		AND (?='rules' OR EXISTS(SELECT 1 FROM reaction_passes WHERE track_id=t.id AND stage='rules' AND done=1))`, task.MediaID, task.Stage).Scan(&track, &p.Duration)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM reaction_passes WHERE track_id=? AND stage=? AND profile<>?`, track, task.Stage, profile); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO reaction_passes(track_id,stage,profile) VALUES(?,?,?)`, track, task.Stage, profile); err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, `SELECT id,next_idx,COALESCE((SELECT MAX(idx) FROM cues WHERE media_file_id=?),-1)
		FROM reaction_passes WHERE track_id=? AND stage=? AND done=0`, task.MediaID, track, task.Stage).Scan(&p.ID, &p.Next, &p.Last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, tx.Commit()
}

// SaveReactions atomically advances one bounded window, including negative
// results. Refuse late model responses after an archive or track replacement.
func (s *Store) SaveReactions(ctx context.Context, p *ReactionPass, next int, hits []Reaction) (bool, error) {
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollbackTx(tx)
	res, err := tx.ExecContext(ctx, `UPDATE reaction_passes SET next_idx=?,done=?,retry_at=0
		WHERE id=? AND next_idx=? AND done=0 AND EXISTS(SELECT 1 FROM media_files WHERE id=? AND archived=0 AND status='indexed')`, next, next > p.Last, p.ID, p.Next, p.MediaID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	for _, h := range hits {
		if _, err := tx.ExecContext(ctx, `INSERT INTO reactions(pass_id,idx,tag,source) VALUES(?,?,?,?)`, p.ID, h.Idx, h.Tag, h.Source); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	p.Next = next
	return true, nil
}

// DelayReactions prevents a broken model or file from monopolizing backfill.
// The existing queue still owns retries for a job already in flight.
func (s *Store) DelayReactions(ctx context.Context, id int64) error {
	_, err := s.writeDB.ExecContext(ctx, `UPDATE reaction_passes SET retry_at=? WHERE id=?`, time.Now().Add(time.Hour).UnixMilli(), id)
	return err
}

// NextVisualCue seeks directly to the next candidate. Several tags for
// the same response require only one storyboard and one model call.
func (s *Store) NextVisualCue(ctx context.Context, p *ReactionPass) (*Cue, error) {
	var c Cue
	// Seek once per upstream pass, then fetch one cue. Sorting the entire
	// remaining set on each call is quadratic for a dense reaction track.
	err := s.db.QueryRowContext(ctx, `SELECT q.idx,q.start_sec,q.end_sec
		FROM cues q JOIN reaction_passes v ON v.track_id=q.track_id
		JOIN media_files m ON m.id=q.media_file_id
		WHERE v.id=? AND q.media_file_id=? AND m.archived=0 AND m.status='indexed'
		AND q.idx=(SELECT MIN((SELECT idx FROM reactions WHERE pass_id=a.id AND idx>=? ORDER BY idx LIMIT 1))
		FROM reaction_passes a WHERE a.track_id=v.track_id AND a.stage<>'vision')`, p.ID, p.MediaID, p.Next).Scan(&c.Idx, &c.StartSec, &c.EndSec)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

// ReactionMatch links the anchor cue to its existing clip editor chunk.
type ReactionMatch struct {
	Source           string
	MediaID          int64
	Idx, First, Last int
}

// SearchReactions ranks visual observations first, then direct captions,
// then guesses. Deduplicate the same tag across analysis stages before paging.
func (s *Store) SearchReactions(tag, show string, offset, limit int) ([]ReactionMatch, int64, error) {
	const matches = ` FROM reactions r JOIN reaction_passes a ON a.id=r.pass_id
		JOIN subtitle_tracks t ON t.id=a.track_id JOIN media_files m ON m.id=t.media_file_id
		WHERE r.tag=? AND m.archived=0 AND m.status='indexed' AND (?='' OR m.show_title=? COLLATE NOCASE)
		GROUP BY t.media_file_id,r.idx`
	var total int64
	err := s.db.QueryRow(`SELECT COUNT(*) FROM (SELECT 1`+matches+`)`, tag, show, show).Scan(&total)
	if err != nil || int64(offset) >= total {
		return nil, total, err
	}
	rows, err := s.db.Query(`WITH page AS (SELECT t.media_file_id AS media,r.idx,
		MAX(CASE r.source WHEN 'visual' THEN 4 WHEN 'caption' THEN 3 WHEN 'model' THEN 2 ELSE 1 END) AS rank`+matches+`
		ORDER BY rank DESC,media,r.idx LIMIT ? OFFSET ?)
		SELECT page.media,page.idx,page.rank,c.start_cue_idx,c.end_cue_idx FROM page
		JOIN cues q ON q.media_file_id=page.media AND q.idx=page.idx JOIN chunks c ON c.id=q.chunk_id
		ORDER BY page.rank DESC,page.media,page.idx`, tag, show, show, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer closeRows(rows)
	var out []ReactionMatch
	for rows.Next() {
		var m ReactionMatch
		var rank int
		if err := rows.Scan(&m.MediaID, &m.Idx, &rank, &m.First, &m.Last); err != nil {
			return nil, 0, err
		}
		m.Source = []string{"", "inferred", "model", "caption", "visual"}[rank]
		out = append(out, m)
	}
	return out, total, rows.Err()
}

// ReactionQueueBusy holds back new batches while local work is outstanding.
func (s *Store) ReactionQueueBusy(ctx context.Context) (bool, error) {
	var busy bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE type='reactions' AND status IN ('queued','running'))`).Scan(&busy)
	return busy, err
}

// ReactionCues reads a bounded transcript window only for the active pass.
func (s *Store) ReactionCues(ctx context.Context, p *ReactionPass, lo, hi int) ([]Cue, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT q.idx,q.start_sec,q.end_sec,q.text FROM cues q
		JOIN reaction_passes a ON a.track_id=q.track_id JOIN media_files m ON m.id=q.media_file_id
		WHERE a.id=? AND m.id=? AND m.archived=0 AND m.status='indexed' AND q.idx>=? AND q.idx<? ORDER BY q.idx`, p.ID, p.MediaID, lo, hi)
	if err != nil {
		return nil, err
	}
	defer closeRows(rows)
	var cues []Cue
	for rows.Next() {
		var c Cue
		if err := rows.Scan(&c.Idx, &c.StartSec, &c.EndSec, &c.Text); err != nil {
			return nil, err
		}
		cues = append(cues, c)
	}
	return cues, rows.Err()
}
