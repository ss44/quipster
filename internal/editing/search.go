package editing

import (
	"errors"
	"slices"
	"strings"

	"quipster/internal/search"
	"quipster/internal/store"
)

// Filter constrains a bounded page of ranked candidates.
type Filter struct {
	Query         string   `json:"query,omitempty"`
	ChunkID       string   `json:"chunkId,omitempty" jsonschema:"Seed for find_similar_clips"`
	Show          string   `json:"show,omitempty"`
	Title         string   `json:"title,omitempty"`
	Kind          string   `json:"kind,omitempty" jsonschema:"movie or episode"`
	Mode          string   `json:"mode,omitempty" jsonschema:"auto, keyword, semantic, hybrid or reactions"`
	ExcludeMedia  []int64  `json:"excludeMediaIds,omitempty"`
	ExcludeChunks []string `json:"excludeChunkIds,omitempty"`
	MinDuration   float64  `json:"minDurationSec,omitempty"`
	MaxDuration   float64  `json:"maxDurationSec,omitempty"`
	MaxDensity    float64  `json:"maxWordsPerSec,omitempty"`
	MinGap        float64  `json:"minCueGapSec,omitempty"`
	MinScore      float64  `json:"minScore,omitempty"`
	Season        int      `json:"season,omitempty"`
	Episode       int      `json:"episode,omitempty"`
	MinWidth      int      `json:"minWidth,omitempty"`
	MinHeight     int      `json:"minHeight,omitempty"`
	MaxPerEpisode int      `json:"maxPerEpisode,omitempty"`
	MaxPerTitle   int      `json:"maxPerTitle,omitempty"`
	Limit         int      `json:"limit,omitempty"`
	Page          int      `json:"page,omitempty"`
	Exact         bool     `json:"exactPhrase,omitempty"`
	Context       bool     `json:"includeContext,omitempty"`
}

// Candidate includes editing metrics without internal media paths.
type Candidate struct {
	Reaction  *search.Evidence `json:"reaction,omitempty"`
	ChunkID   string           `json:"chunkId"`
	Text      string           `json:"text"`
	Title     string           `json:"title"`
	Show      string           `json:"show"`
	Before    []search.CueDTO  `json:"contextBefore,omitempty"`
	After     []search.CueDTO  `json:"contextAfter,omitempty"`
	MediaID   int64            `json:"mediaId"`
	Season    int              `json:"season"`
	Episode   int              `json:"episode"`
	Start     float64          `json:"startSec"`
	End       float64          `json:"endSec"`
	Duration  float64          `json:"durationSec"`
	Width     int              `json:"width"`
	Height    int              `json:"height"`
	Score     float64          `json:"score"`
	Density   float64          `json:"wordsPerSec"`
	GapBefore float64          `json:"cueGapBeforeSec"`
	GapAfter  float64          `json:"cueGapAfterSec"`
}

// Results reports actual mode and pagination over the unfiltered shortlist.
type Results struct {
	Mode     string      `json:"mode"`
	Hits     []Candidate `json:"hits"`
	NextPage int         `json:"nextPage,omitempty"`
}

func (f Filter) matches(h search.Hit, m *store.MediaFile) bool {
	if m.Width < f.MinWidth || m.Height < f.MinHeight {
		return false
	}
	if f.Season > 0 && f.Season != m.Season || f.Episode > 0 && f.Episode != m.Episode {
		return false
	}
	if f.Kind == "movie" && m.ShowTitle != "" || f.Kind == "episode" && m.ShowTitle == "" {
		return false
	}
	if !contains(m.Title, f.Title) || f.Exact && !contains(h.Text, f.Query) {
		return false
	}
	return true
}

func contains(text, query string) bool {
	return strings.Contains(strings.ToLower(text), strings.ToLower(strings.TrimSpace(query)))
}

func (f Filter) candidate(h search.Hit, m *store.MediaFile) (Candidate, bool) {
	dur := h.EndSec - h.StartSec
	if dur <= 0 || dur < f.MinDuration || f.MaxDuration > 0 && dur > f.MaxDuration || h.Score < f.MinScore {
		return Candidate{}, false
	}
	c := Candidate{
		Reaction: h.Reaction, ChunkID: h.ChunkID, MediaID: h.MediaID, Start: h.StartSec, End: h.EndSec,
		Duration: round(dur), Width: m.Width, Height: m.Height,
		Title: m.Title, Show: m.ShowTitle, Season: m.Season, Episode: m.Episode,
		Score: h.Score, Text: h.Text, Density: round(float64(len(strings.Fields(h.Text))) / dur),
	}
	c.GapBefore, c.GapAfter = h.StartSec, max(0, m.DurationSec-h.EndSec)
	if len(h.Before) > 0 {
		c.GapBefore = max(0, h.StartSec-h.Before[len(h.Before)-1].End)
	}
	if len(h.After) > 0 {
		c.GapAfter = max(0, h.After[0].Start-h.EndSec)
	}
	if f.Context {
		c.Before, c.After = h.Before, h.After
	}
	return c, min(c.GapBefore, c.GapAfter) >= f.MinGap && (f.MaxDensity <= 0 || c.Density <= f.MaxDensity)
}

// Find searches one 50-hit page so restrictive client filters cannot trigger
// an unbounded search loop. Similarity uses the seed dialog and excludes it.
func (s *Service) Find(f Filter, similar bool) (Results, error) {
	if similar {
		ch, err := s.chunk(f.ChunkID)
		if err != nil {
			return Results{}, err
		}
		f.Query = ch.Text
		f.ExcludeChunks = append(f.ExcludeChunks, f.ChunkID)
		if f.Mode == "" {
			f.Mode = "semantic"
		}
	}
	if strings.TrimSpace(f.Query) == "" || len(f.Query) > 2048 || len(f.ExcludeChunks)+len(f.ExcludeMedia) > 200 {
		return Results{}, errors.New("INVALID_SEARCH")
	}
	if !slices.Contains([]string{"", "movie", "episode"}, f.Kind) || !slices.Contains([]string{"", "auto", "keyword", "hybrid", "semantic", search.ModeReactions}, f.Mode) {
		return Results{}, errors.New("INVALID_FILTER")
	}
	if f.Limit <= 0 {
		f.Limit = 10
	}
	if f.Exact {
		f.Mode = "keyword"
	}
	resp, err := s.search.Search(f.Query, f.Show, f.Page, 50, f.Mode)
	if err != nil {
		return Results{}, errors.New("SEARCH_UNAVAILABLE")
	}
	out := Results{Hits: []Candidate{}, Mode: resp.Mode}
	if int64(resp.Page) < resp.TotalPages {
		out.NextPage = resp.Page + 1
	}
	out.Hits = s.filterHits(f, resp.Hits)
	return out, nil
}

func (s *Service) filterHits(f Filter, hits []search.Hit) []Candidate {
	counts := map[int64]int{}
	titles := map[string]int{}
	results := []Candidate{}
	for _, h := range hits {
		if slices.Contains(f.ExcludeMedia, h.MediaID) || slices.Contains(f.ExcludeChunks, h.ChunkID) {
			continue
		}
		m, err := s.media(h.MediaID)
		if err != nil || !f.matches(h, m) {
			continue
		}
		title := m.ShowTitle
		if title == "" {
			title = m.Title
		}
		if f.MaxPerTitle > 0 && titles[title] >= f.MaxPerTitle || f.MaxPerEpisode > 0 && counts[h.MediaID] >= f.MaxPerEpisode {
			continue
		}
		if item, ok := f.candidate(h, m); ok {
			results = append(results, item)
			counts[h.MediaID]++
			titles[title]++
			if len(results) >= min(20, f.Limit) {
				break
			}
		}
	}
	return results
}
