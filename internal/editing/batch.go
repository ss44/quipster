package editing

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"quipster/internal/clips"
)

const maxBatch = 20

// BatchRequest preserves client order and applies one render profile to the entire edit.
type BatchRequest struct {
	Collection string      `json:"collection,omitempty" jsonschema:"Saved collection instead of clips"`
	Preset     string      `json:"preset,omitempty" jsonschema:"Defaults to editor_1080p. See get_capabilities for profiles."`
	Clips      []Selection `json:"clips,omitempty" jsonschema:"1 to 20 selections in timeline order"`
	Subtitles  bool        `json:"includeSubtitles,omitempty" jsonschema:"Include clip-relative SRT in the returned manifest"`
}

// Collection is a private reusable list of selections. Quote references are
// resolved again at preparation time, since a library may have changed.
type Collection struct {
	Name  string      `json:"name"`
	Clips []Selection `json:"clips"`
}

// SaveCollection creates or replaces an ordered named selection.
func (s *Service) SaveCollection(owner string, c Collection) (Collection, error) {
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" || len(c.Name) > 120 || len(c.Clips) == 0 || len(c.Clips) > maxBatch {
		return Collection{}, errors.New("INVALID_COLLECTION")
	}
	for _, sel := range c.Clips {
		if _, err := s.resolve(sel, s.clips.Config().MaxClipSec); err != nil {
			return Collection{}, err
		}
	}
	if err := s.save(owner, "collection", c.Name, c); err != nil {
		return Collection{}, err
	}
	return c, nil
}

func (s *Service) save(owner, kind, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil || s.st.SaveEdit(owner, kind, name, string(data)) != nil {
		return errors.New("EDIT_SAVE_FAILED")
	}
	return nil
}

// Collection returns one private selection.
func (s *Service) Collection(owner, name string) (Collection, error) {
	var c Collection
	data, err := s.st.LoadEdit(owner, "collection", name)
	if err != nil || json.Unmarshal([]byte(data), &c) != nil {
		return Collection{}, errors.New("COLLECTION_NOT_FOUND")
	}
	return c, nil
}

// Collections lists saved names, most recent first.
func (s *Service) Collections(owner string, offset int) ([]string, error) {
	return s.st.EditNames(owner, "collection", max(0, offset))
}

// Asset describes a single render, including a machine-readable failure when
// unavailable. Download URLs are minted at read time and never persisted.
type Asset struct {
	AssetID      string `json:"assetId,omitempty"`
	Status       string `json:"status"`
	Code         string `json:"errorCode,omitempty"`
	Filename     string `json:"filename,omitempty"`
	DownloadURL  string `json:"downloadUrl,omitempty"`
	MIME         string `json:"mimeType,omitempty"`
	Transcript   string `json:"transcript,omitempty"`
	SRT          string `json:"srt,omitempty"`
	CaptionError string `json:"captionError,omitempty"`
	Technical
	Source   Selection `json:"source"`
	Expires  int64     `json:"expiresAtUnix,omitempty"`
	Size     int64     `json:"sizeBytes,omitempty"`
	JobID    int64     `json:"jobId,omitempty"`
	Progress float64   `json:"progress"`
}

// Batch identifies the saved manifest for polling and timeline export.
type Batch struct {
	ID        string  `json:"batchId"`
	Preset    string  `json:"preset"`
	Status    string  `json:"status"`
	Assets    []Asset `json:"assets"`
	Retry     int     `json:"retryAfterMs,omitempty"`
	Subtitles bool    `json:"includeSubtitles"`
}

func (s *Service) selections(owner string, in BatchRequest) (BatchRequest, error) {
	if in.Collection != "" {
		if len(in.Clips) != 0 {
			return BatchRequest{}, errors.New("AMBIGUOUS_SELECTION")
		}
		c, err := s.Collection(owner, in.Collection)
		if err != nil {
			return BatchRequest{}, err
		}
		in.Clips = c.Clips
	}
	if in.Preset == "" {
		in.Preset = "editor_1080p"
	}
	if !clips.IsEditorPreset(in.Preset) && !slices.Contains([]string{"accurate", "preview", "gif"}, in.Preset) {
		return BatchRequest{}, errors.New("INVALID_PRESET")
	}
	if len(in.Clips) == 0 || len(in.Clips) > maxBatch {
		return BatchRequest{}, errors.New("INVALID_BATCH_SIZE")
	}
	return in, nil
}

// Prepare queues cache misses through the normal bounded clip worker pool.
func (s *Service) Prepare(ctx context.Context, owner string, in BatchRequest) (Batch, error) {
	in, err := s.selections(owner, in)
	if err != nil {
		return Batch{}, err
	}
	b := Batch{ID: rand.Text(), Preset: in.Preset, Subtitles: in.Subtitles, Assets: make([]Asset, len(in.Clips))}
	for i, sel := range in.Clips {
		if err := ctx.Err(); err != nil {
			return Batch{}, err
		}
		b.Assets[i] = s.enqueue(sel, in.Preset)
	}
	if err := s.save(owner, "batch", b.ID, b); err != nil {
		return Batch{}, err
	}
	return s.refresh(ctx, b), nil
}

func (s *Service) renderRequest(sel Selection, mode string) (Asset, clips.Request) {
	cfg := s.clips.Config()
	limit := cfg.MaxClipSec
	if mode == "gif" {
		limit = min(limit, cfg.MaxGifSec)
	}
	src, err := s.resolve(sel, limit)
	if err != nil {
		return Asset{Status: "failed", Code: err.Error()}, clips.Request{}
	}
	r := clips.Request{MediaID: src.MediaID, Start: src.Start, End: src.End, Mode: mode}
	if _, _, err = s.clips.Validate(r); err != nil {
		return Asset{Status: "failed", Code: "INVALID_CLIP"}, clips.Request{}
	}
	return Asset{Source: src, AssetID: s.clips.CacheKey(r)}, r
}

func (s *Service) enqueue(sel Selection, mode string) Asset {
	a, r := s.renderRequest(sel, mode)
	if a.Code != "" {
		return a
	}
	e, err := s.clips.Cached(a.AssetID)
	if err == nil && e == nil {
		a.JobID, _, err = s.st.EnqueueUniqueJob("clip", clips.AsyncJobPayload(r), 1)
	}
	if err != nil {
		a.Status, a.Code = "failed", "QUEUE_UNAVAILABLE"
	}
	return a
}

// StatusRequest accepts an edit batch or an existing create_clip job.
type StatusRequest struct {
	BatchID string `json:"batchId,omitempty"`
	JobID   int64  `json:"jobId,omitempty"`
}

// Status reconstructs one live manifest without trusting stored ready flags.
func (s *Service) Status(ctx context.Context, owner string, in StatusRequest) (Batch, error) {
	if in.JobID > 0 && in.BatchID == "" {
		j, err := s.st.ClipJob(in.JobID)
		if err != nil || j == nil || j.Type != "clip" {
			return Batch{}, errors.New("CLIP_JOB_NOT_FOUND")
		}
		r, err := clips.ParseAsyncJobPayload(j.Payload, s.clips.Config().DefaultPadMs)
		if err != nil {
			return Batch{}, errors.New("INVALID_CLIP_JOB")
		}
		a := s.FromRequest(ctx, r, j.ID)
		return summarize(Batch{Assets: []Asset{a}, Preset: r.Mode}), nil
	}
	var b Batch
	data, err := s.st.LoadEdit(owner, "batch", in.BatchID)
	if in.JobID != 0 || err != nil || json.Unmarshal([]byte(data), &b) != nil {
		return Batch{}, errors.New("BATCH_NOT_FOUND")
	}
	return s.refresh(ctx, b), nil
}

// FromRequest gives legacy create_clip callers the same asset descriptor.
func (s *Service) FromRequest(ctx context.Context, r clips.Request, jobID int64) Asset {
	pad := float64(r.PadMs) / 1000
	src := Selection{MediaID: r.MediaID, Start: max(0, r.Start-pad), End: r.End + pad}
	return s.current(ctx, Asset{Source: src, JobID: jobID, AssetID: s.clips.CacheKey(r)}, false)
}

func (s *Service) refresh(ctx context.Context, b Batch) Batch {
	for i, a := range b.Assets {
		if a.Code == "" {
			b.Assets[i] = s.current(ctx, a, b.Subtitles)
		}
	}
	return summarize(b)
}

func summarize(b Batch) Batch {
	b.Status = "ready"
	for _, a := range b.Assets {
		switch a.Status {
		case "queued", "running":
			b.Status = "pending"
			b.Retry = 2000
			return b
		case "failed", "expired":
			b.Status = "failed"
		}
	}
	return b
}

func (s *Service) current(ctx context.Context, a Asset, subs bool) Asset {
	if _, err := s.media(a.Source.MediaID); err != nil {
		a.Status, a.Code = "failed", "MEDIA_UNAVAILABLE"
		return a
	}
	e, err := s.clips.Cached(a.AssetID)
	if err != nil {
		a.Status, a.Code = "failed", "CACHE_UNAVAILABLE"
		return a
	}
	if e != nil && e.Kind == "clip" {
		a.Status, a.Progress = "ready", 1
		s.describe(ctx, &a, e)
		s.addCaptions(&a, subs)
		return a
	}
	if a.JobID > 0 {
		j, jerr := s.st.ClipJob(a.JobID)
		if jerr == nil && j != nil && j.Type == "clip" {
			switch j.Status {
			case "queued", "running":
				a.Status, a.Progress = j.Status, j.Progress
				return a
			case "error":
				a.Status, a.Code = "failed", "RENDER_FAILED"
				return a
			}
		}
	}
	a.Status, a.Code = "expired", "ASSET_EXPIRED"
	return a
}

func (s *Service) addCaptions(a *Asset, subs bool) {
	t, err := s.captions(a.Source, "json", true)
	if err != nil {
		a.CaptionError = "TRANSCRIPT_UNAVAILABLE"
		return
	}
	lines := make([]string, 0, len(t.Cues))
	for _, c := range t.Cues {
		lines = append(lines, c.Text)
	}
	a.Transcript = strings.Join(lines, " ")
	if len(a.Transcript) > 4096 {
		a.Transcript = ""
		a.CaptionError = "EXPORT_SUBTITLES_SEPARATELY"
	}
	if subs {
		var sub strings.Builder
		for i, c := range t.Cues {
			writeCaption(&sub, i+1, c.Start, c.End, c.Text, "srt")
		}
		if sub.Len() > 8192 {
			a.CaptionError = "EXPORT_SUBTITLES_SEPARATELY"
			return
		}
		a.SRT = sub.String()
	}
}
