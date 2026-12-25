package search

import (
	"fmt"
	"html"
	"math"
	"strings"

	meili "github.com/meilisearch/meilisearch-go"

	"quipster/internal/indexer"
	"quipster/internal/reactions"
	"quipster/internal/store"
)

// Evidence distinguishes explicit captions and model observations from
// matches inferred through phrases or semantic similarity.
type Evidence struct {
	Tag    string `json:"tag"`
	Source string `json:"source"`
}

// Keep ordinary dialog pagination intact. Only whole reaction terms
// get a small, separate preview on the first page of automatic search.
func (s *Service) previewReactions(q, show string) []Hit {
	tag, _ := reactions.Lookup(q)
	if tag == "" || strings.Contains(q, `"`) {
		return nil
	}
	hits, _, err := s.localReactions(tag, show, 0, 3)
	if err != nil {
		return nil
	}
	return hits
}

func (s *Service) searchReactions(resp *Response, show string) (*Response, error) {
	resp.Mode = ModeReactions
	if strings.TrimSpace(resp.Query) == "" || resp.Page > math.MaxInt/resp.PerPage {
		return resp, nil
	}
	tag, prompt := reactions.Lookup(resp.Query)
	offset := (resp.Page - 1) * resp.PerPage
	limit := resp.PerPage
	// Fetch the entire small local set before merging so semantic duplicates
	// cannot drift between pages as the requested page size changes.
	const sparse = 20
	if resp.SemanticAvailable {
		limit = max(limit, sparse)
	}
	hits, total, err := s.localReactions(tag, show, offset, limit)
	if err != nil {
		return nil, err
	}
	if resp.SemanticAvailable && total < sparse {
		if offset > 0 {
			hits, _, err = s.localReactions(tag, show, 0, sparse)
			if err != nil {
				return nil, err
			}
		}
		if tag == "" {
			tag = strings.TrimSpace(resp.Query)
		}
		hits = s.supplement(hits, tag, prompt, show)
		total = int64(len(hits))
		hits = hits[min(offset, len(hits)):]
	}
	resp.TotalHits = total
	resp.TotalPages = (total + int64(resp.PerPage) - 1) / int64(resp.PerPage)
	resp.Hits = hits[:min(resp.PerPage, len(hits))]
	return resp, nil
}

func (s *Service) localReactions(tag, show string, offset, limit int) ([]Hit, int64, error) {
	hits := []Hit{}
	if tag == "" {
		return hits, 0, nil
	}
	matches, total, err := s.st.SearchReactions(tag, show, offset, limit)
	if err != nil {
		return nil, 0, err
	}
	for _, match := range matches {
		hit, hitErr := s.reactionHit(tag, match)
		if hitErr != nil {
			return nil, 0, hitErr
		}
		if hit != nil {
			hits = append(hits, *hit)
		}
	}
	return hits, total, nil
}

func (s *Service) reactionHit(tag string, r store.ReactionMatch) (*Hit, error) {
	m, err := s.st.GetMedia(r.MediaID)
	if err != nil || m == nil || m.Archived || m.Status != "indexed" {
		return nil, err
	}
	cues, before, after, err := s.st.CuesInRange(m.ID, r.Idx, r.Idx)
	if err != nil || len(cues) == 0 {
		return nil, err
	}
	c := cues[0]
	start, end := reactions.Bounds(c.StartSec, c.EndSec, m.DurationSec)
	if end <= start {
		return nil, nil
	}
	return &Hit{
		Reaction: &Evidence{Tag: tag, Source: r.Source},
		ChunkID:  indexer.DocID(m.ID, r.First, r.Last), Text: c.Text, TextMarked: html.EscapeString(c.Text),
		MediaID: m.ID, MediaTitle: mediaTitleFor(m), ShowTitle: m.ShowTitle, Season: m.Season, Episode: m.Episode, Year: m.Year,
		ContainerExt: containerExt(m.Container), FilePath: m.Path, StartSec: start, EndSec: end,
		ThumbURL: fmt.Sprintf("/api/thumb/%d?t=%.1f&w=320", m.ID, c.StartSec),
		Cues:     CueDTOs(cues), Before: CueDTOs(before), After: CueDTOs(after),
	}, nil
}

// supplement is best effort. An unavailable embedder must not hide cached
// observations. Similar dialog is a suggestion, never visual evidence.
func (s *Service) supplement(hits []Hit, tag, prompt, show string) []Hit {
	req := meili.SearchRequest{Limit: 20, ShowRankingScore: true, Hybrid: &meili.SearchRequestHybrid{Embedder: s.ix.EmbedderName(), SemanticRatio: 1}}
	if strings.TrimSpace(show) != "" {
		req.Filter = fmt.Sprintf(`showTitle = "%s"`, escape(show))
	}
	res, err := s.ix.Client().Index(indexer.IndexName).Search(prompt, &req)
	if err != nil {
		return hits
	}
	var related Response
	if _, err = s.appendHits(&related, res); err != nil {
		return hits
	}
	seen := map[string]bool{}
	for _, h := range hits {
		seen[h.ChunkID] = true
	}
	for _, h := range related.Hits {
		if seen[h.ChunkID] || h.Score < 0.65 || len(h.Cues) == 0 {
			continue
		}
		seen[h.ChunkID] = true
		h.Reaction = &Evidence{Tag: tag, Source: "semantic"}
		h.TextMarked = html.EscapeString(h.Text)
		h.StartSec = max(0, h.StartSec-2.5)
		hits = append(hits, h)
	}
	return hits
}
