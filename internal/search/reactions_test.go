package search

import (
	"testing"

	"github.com/stretchr/testify/require"

	"quipster/internal/indexer"
	"quipster/internal/store"
)

func addReactions(t *testing.T, fx *searchFixture) {
	t.Helper()
	require.NoError(t, fx.st.SetMediaStatus(fx.id, "indexed", ""))
	pass, err := fx.st.BeginReactionPass(t.Context(), store.ReactionTask{MediaID: fx.id, Stage: "rules"}, "test")
	require.NoError(t, err)
	ok, err := fx.st.SaveReactions(t.Context(), pass, 4, []store.Reaction{
		{Tag: "offended", Idx: 2, Source: "inferred"}, {Tag: "offended", Idx: 3, Source: "caption"},
	})
	require.NoError(t, err)
	require.True(t, ok)
}

func TestReactionSearch(t *testing.T) {
	fx := newSearchFixture(t)
	addReactions(t, fx)
	resp, err := fx.svc.Search("insulted", "Lost", 1, 1, "reactions")
	require.NoError(t, err)
	require.Equal(t, "reactions", resp.Mode)
	require.EqualValues(t, 2, resp.TotalPages)
	require.EqualValues(t, 2, resp.TotalHits)
	require.Len(t, resp.Hits, 1)
	h := resp.Hits[0]
	require.Equal(t, &Evidence{Tag: "offended", Source: "caption"}, h.Reaction)
	require.Equal(t, indexer.DocID(fx.id, 2, 3), h.ChunkID)
	require.Equal(t, 0.5, h.StartSec)
	require.Equal(t, 4.75, h.EndSec)
	require.Len(t, h.Cues, 1)
	require.Equal(t, 3, h.Cues[0].Idx)
	require.Len(t, h.Before, 1)
	require.Empty(t, h.After)
	require.NotNil(t, resp.TitleMatches)
	resp, err = fx.svc.Search("Offended", "", 2, 1, "reactions")
	require.NoError(t, err)
	require.Equal(t, "inferred", resp.Hits[0].Reaction.Source)
	require.Zero(t, resp.Hits[0].StartSec)
	for _, q := range []string{"offended", "unknown", ""} {
		resp, err = fx.svc.Search(q, "Other show", 1, 20, "reactions")
		require.NoError(t, err)
		require.Equal(t, []Hit{}, resp.Hits)
	}
	require.Zero(t, fx.f.reqCount())
	resp, err = fx.svc.Search("offended", "", 1, 20, "")
	require.NoError(t, err)
	require.Empty(t, resp.Hits)
	require.Len(t, resp.ReactionPreview, 2)
	resp, err = fx.svc.Search(`"offended"`, "", 1, 20, "")
	require.NoError(t, err)
	require.Empty(t, resp.ReactionPreview)
	_, err = fx.st.DB().Exec("UPDATE media_files SET archived=1 WHERE id=?", fx.id)
	require.NoError(t, err)
	resp, err = fx.svc.Search("offended", "", 1, 20, ModeReactions)
	require.NoError(t, err)
	require.Empty(t, resp.Hits)
	require.Zero(t, resp.TotalHits)
}

func TestSemanticReactionSuggestions(t *testing.T) {
	fx := newSemanticFixture(t)
	addReactions(t, fx)
	fx.f.hits = []map[string]any{
		{"id": indexer.DocID(fx.id, 2, 3), "_rankingScore": 0.95},
		{"id": indexer.DocID(fx.id, 0, 1), "_rankingScore": 0.87},
	}
	resp, err := fx.svc.Search("offended", "Lost", 2, 2, ModeReactions)
	require.NoError(t, err)
	require.EqualValues(t, 3, resp.TotalHits)
	require.Len(t, resp.Hits, 1)
	require.Equal(t, "semantic", resp.Hits[0].Reaction.Source)
	require.Contains(t, fx.f.lastReq()["q"], "how dare you")
	require.Equal(t, `showTitle = "Lost"`, fx.f.lastReq()["filter"])
	assertHybrid(t, fx.f, 1, true)
	fx.f.mu.Lock()
	fx.f.fail = true
	fx.f.mu.Unlock()
	resp, err = fx.svc.Search("offended", "", 1, 20, ModeReactions)
	require.NoError(t, err)
	require.Len(t, resp.Hits, 2)
}
