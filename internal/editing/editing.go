// Package editing prepares bounded selections, captions and export manifests
// on top of Quipster's existing search, clip and job services.
package editing

import (
	"crypto/rand"
	"errors"
	"math"
	"net/url"
	"strings"
	"sync"

	"quipster/internal/chunks"
	"quipster/internal/clips"
	"quipster/internal/search"
	"quipster/internal/store"
)

// Service shares the library and render queue with REST. Owner identities are
// supplied by the authenticated adapter, never accepted as tool arguments.
type Service struct {
	st                      *store.Store
	clips                   *clips.Service
	search                  *search.Service
	analysis                chan struct{}
	probes                  map[string]Technical
	probeSlot               chan struct{}
	base, workspace, secret string
	mu                      sync.Mutex
}

// New configures delivery using only operator-selected locations. Relative
// links support same-origin clients when no public URL is configured.
func New(st *store.Store, c *clips.Service, searcher *search.Service, base, workspace string) *Service {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		base = ""
	}
	// A temporary key still permits same-process downloads during a store outage.
	secret := rand.Text()
	if st != nil {
		if key, keyErr := st.EditSigningKey(); keyErr == nil && key != "" {
			secret = key
		}
	}
	return &Service{
		st: st, clips: c, search: searcher,
		base: strings.TrimRight(base, "/"), workspace: workspace, secret: secret,
		probes: map[string]Technical{}, probeSlot: make(chan struct{}, 1),
		analysis: make(chan struct{}, 1),
	}
}

// Selection accepts a quote or an explicit interval in source seconds.
type Selection struct {
	ChunkID string  `json:"chunkId,omitempty" jsonschema:"Use a search hit or supply mediaId and startSec/endSec instead"`
	Label   string  `json:"label,omitempty"`
	MediaID int64   `json:"mediaId,omitempty"`
	Start   float64 `json:"startSec,omitempty"`
	End     float64 `json:"endSec,omitempty"`
	Pre     int     `json:"preRollMs,omitempty" jsonschema:"0-5000 ms clamped at media start"`
	Post    int     `json:"postRollMs,omitempty" jsonschema:"0-5000 ms clamped at known media end"`
}

func (s *Service) chunk(key string) (*store.ChunkWithMedia, error) {
	id, lo, hi, ok := chunks.ParseID(key)
	if !ok {
		return nil, errors.New("INVALID_CHUNK")
	}
	ch, err := s.st.GetChunkByKey(id, lo, hi)
	if err != nil || ch == nil {
		return nil, errors.New("QUOTE_UNAVAILABLE")
	}
	return ch, nil
}

func (s *Service) media(id int64) (*store.MediaFile, error) {
	m, err := s.st.GetMedia(id)
	if err != nil || m == nil || m.Archived {
		return nil, errors.New("MEDIA_UNAVAILABLE")
	}
	return m, nil
}

func (sel Selection) validHandles() bool {
	return len(sel.Label) <= 120 && sel.Pre >= 0 && sel.Pre <= 5000 && sel.Post >= 0 && sel.Post <= 5000
}

func (s *Service) resolve(sel Selection, maxSec float64) (Selection, error) {
	if !sel.validHandles() {
		return Selection{}, errors.New("INVALID_HANDLES_OR_LABEL")
	}
	if sel.ChunkID != "" {
		if sel.MediaID != 0 || sel.Start != 0 || sel.End != 0 {
			return Selection{}, errors.New("AMBIGUOUS_SELECTION")
		}
		ch, err := s.chunk(sel.ChunkID)
		if err != nil {
			return Selection{}, err
		}
		sel.MediaID, sel.Start, sel.End = ch.MediaFileID, ch.StartSec, ch.EndSec
	}
	m, err := s.media(sel.MediaID)
	if err != nil {
		return Selection{}, err
	}
	return sel.interval(m.DurationSec, maxSec)
}

func (sel Selection) interval(duration, maxSec float64) (Selection, error) {
	if sel.Start < 0 || sel.End <= sel.Start || sel.End > 1e8 || (duration > 0 && sel.End > duration+0.5) {
		return Selection{}, errors.New("INVALID_RANGE")
	}
	sel.Start = max(0, sel.Start-float64(sel.Pre)/1000)
	sel.End += float64(sel.Post) / 1000
	if duration > 0 {
		sel.End = min(sel.End, duration)
	}
	sel.Start, sel.End = round(sel.Start), round(sel.End)
	sel.Pre, sel.Post = 0, 0
	if sel.End <= sel.Start {
		return Selection{}, errors.New("INVALID_RANGE")
	}
	if sel.End-sel.Start > maxSec+0.0001 {
		return Selection{}, errors.New("CLIP_TOO_LONG")
	}
	return sel, nil
}

func round(sec float64) float64 { return math.Round(sec*1000) / 1000 }

// Capabilities describes the effective token grants and server limits.
type Capabilities struct {
	SearchModes      []string `json:"searchModes"`
	Presets          []string `json:"presets"`
	Delivery         []string `json:"delivery"`
	Subtitles        []string `json:"subtitles"`
	MaxClipSec       float64  `json:"maxClipSec"`
	MaxGifSec        float64  `json:"maxGifSec"`
	MaxBatch         int      `json:"maxBatch"`
	MaxTranscriptSec int      `json:"maxTranscriptSec"`
	MaxStoryboardSec int      `json:"maxStoryboardSec"`
	MaxFrames        int      `json:"maxFrames"`
	CanClip          bool     `json:"canClip"`
	VisualAnalysis   bool     `json:"visualAnalysis"`
	CanExport        bool     `json:"canExport"`
	AbsoluteURLs     bool     `json:"absoluteUrls"`
}

// Capabilities reports available search modes and render and delivery options.
func (s *Service) Capabilities(semantic, clip, export bool) Capabilities {
	c := Capabilities{
		SearchModes: []string{"keyword", search.ModeReactions}, Presets: []string{}, Delivery: []string{},
		Subtitles: []string{"srt", "vtt", "json"}, MaxTranscriptSec: 300,
		CanClip: clip, VisualAnalysis: clip,
	}
	if semantic {
		c.SearchModes = append(c.SearchModes, "hybrid", "semantic")
	}
	if clip && s.clips != nil {
		cfg := s.clips.Config()
		c.MaxStoryboardSec, c.MaxFrames = 60, 12
		c.MaxClipSec, c.MaxGifSec, c.MaxBatch = cfg.MaxClipSec, min(cfg.MaxClipSec, cfg.MaxGifSec), maxBatch
		c.Presets = append(clips.EditorPresets(), "preview", "accurate", "gif")
		c.AbsoluteURLs = s.base != ""
		c.Delivery = []string{"http", "otio"}
		c.CanExport = export && s.workspace != ""
		if c.CanExport {
			c.Delivery = append(c.Delivery, "workspace")
		}
	}
	return c
}
