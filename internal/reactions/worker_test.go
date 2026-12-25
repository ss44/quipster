package reactions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"quipster/internal/store"
)

func library(t *testing.T, lines ...string) (*store.Store, int64) {
	t.Helper()
	st, err := store.Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	id, _, err := st.UpsertMedia("/private/title.mkv", "mkv", 100, 2, "Pilot", 2025, 1, 1, "Show")
	require.NoError(t, err)
	track, err := st.ReplaceTrack(id, &store.SubtitleTrack{Source: "embedded"})
	require.NoError(t, err)
	cues := make([]store.Cue, len(lines))
	chunks := make([]store.Chunk, len(lines))
	for i, s := range lines {
		cues[i] = store.Cue{Idx: i, Text: s, StartSec: float64(i * 3), EndSec: float64(i*3 + 1)}
		chunks[i] = store.Chunk{StartCueIdx: i, EndCueIdx: i, Text: s}
	}
	require.NoError(t, st.ReplaceCues(id, track, cues))
	require.NoError(t, st.ReplaceChunks(id, chunks))
	require.NoError(t, st.SetMediaStatus(id, "indexed", ""))
	return st, id
}

func runStage(t *testing.T, w Worker, stage string) {
	t.Helper()
	ctx := t.Context()
	last, err := w.enqueue(ctx, 0)
	require.NoError(t, err)
	require.Positive(t, last)
	claimStage(t, w, stage)
}

func claimStage(t *testing.T, w Worker, stage string) {
	t.Helper()
	ctx := t.Context()
	job, err := w.Store.ClaimJob(ctx, "test", []string{"reactions"})
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Contains(t, job.Payload, stage)
	require.Negative(t, job.Priority)
	require.NoError(t, w.Handle(ctx, job, func(float64) {}))
	require.NoError(t, w.Store.FinishJob(job.ID, "done", ""))
}

func TestBackfill(t *testing.T) {
	st, id := library(t, "They talked about clapping.", "[AUDIENCE APPLAUDS]", "(gasps)", "You did WHAT?!", "I don’t understand.", "[offended] How dare you!", "[silence]", "I’m flapping.")
	w := Worker{Store: st}
	runStage(t, w, "rules")
	for _, tc := range []struct {
		query, tag, source string
		idx                int
	}{
		{"applause", "clapping", "caption", 1}, {"gasp", "gasping", "caption", 2}, {"speechless", "dumbfounded", "inferred", 2},
		{"bewildered", "bewildered", "inferred", 4}, {"Offended", "offended", "caption", 5}, {"disbelief", "incredulous", "inferred", 3},
	} {
		tag, prompt := Lookup(tc.query)
		require.Equal(t, tc.tag, tag)
		require.Contains(t, prompt, tag)
		matches, total, err := st.SearchReactions(tag, "show", 0, 1)
		require.NoError(t, err)
		require.Positive(t, total)
		require.Len(t, matches, 1)
		require.Equal(t, tc.source, matches[0].Source)
		require.Equal(t, tc.idx, matches[0].Idx)
	}
	matches, total, err := st.SearchReactions("dumbfounded", "", 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Equal(t, 3, matches[0].Idx)
	_, total, err = st.SearchReactions("clapping", "", 0, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	last, err := w.enqueue(t.Context(), 0)
	require.NoError(t, err)
	require.Zero(t, last)
	_, err = st.DB().Exec("UPDATE media_files SET archived=1 WHERE id=?", id)
	require.NoError(t, err)
	_, total, err = st.SearchReactions("clapping", "", 0, 20)
	require.NoError(t, err)
	require.Zero(t, total)
}

func TestModelPipeline(t *testing.T) {
	lines := make([]string, 26)
	for i := range lines {
		lines[i] = "Ordinary line"
	}
	lines[23] = "I sold your car."
	lines[24] = "Really?"
	st, id := library(t, lines...)
	var textCalls, visionCalls int
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		raw := string(body)
		if r.Header.Get("Authorization") != "Bearer fake" || strings.Contains(raw, "/private") {
			t.Error("incorrect auth or leaked path")
		}
		if strings.Contains(raw, "data:image/jpeg;base64,") {
			visionCalls++
			if strings.Contains(raw, "Really?") {
				t.Error("visual stage should be independent of text")
			}
		} else {
			textCalls++
			if !strings.Contains(raw, "I sold your car.") || !strings.Contains(raw, "Really?") {
				t.Error("missing overlap")
			}
		}
		answer := `{"reactions":[{"idx":24,"tags":["shocked","surprised","not-a-tag"]},{"idx":100,"tags":["angry"]}]}`
		if err := json.NewEncoder(rw).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": answer}}}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	w := Worker{Store: st, Models: Models{URL: server.URL, Key: "fake", Text: "local", Vision: "vision"}, Storyboard: func(_ context.Context, mediaID int64, lo, hi float64) ([]byte, error) {
		require.Equal(t, id, mediaID)
		require.Equal(t, 69.5, lo)
		require.Equal(t, 73.75, hi)
		return []byte("jpeg"), nil
	}}
	require.NoError(t, w.Models.Validate())
	runStage(t, w, "rules")
	runStage(t, w, "text")
	rows, _, err := st.SearchReactions("shocked", "", 0, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "model", rows[0].Source)
	claimStage(t, w, "vision")
	rows, n, err := st.SearchReactions("shocked", "", 0, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Equal(t, "visual", rows[0].Source)
	last, err := w.enqueue(t.Context(), 0)
	require.NoError(t, err)
	require.Zero(t, last)
	require.Equal(t, 2, textCalls)
	require.Equal(t, 1, visionCalls)
}

func TestResumeAndInvalidation(t *testing.T) {
	st, id := library(t, "one", "two")
	ctx := t.Context()
	task := store.ReactionTask{Stage: "rules", MediaID: id}
	p, err := st.BeginReactionPass(ctx, task, "1")
	require.NoError(t, err)
	ok, err := st.SaveReactions(ctx, p, 1, nil)
	require.NoError(t, err)
	require.True(t, ok)
	retry, err := st.BeginReactionPass(ctx, task, "1")
	require.NoError(t, err)
	require.Equal(t, p, retry)
	track, err := st.ReplaceTrack(id, &store.SubtitleTrack{Source: "sidecar"})
	require.NoError(t, err)
	partial, err := st.BeginReactionPass(ctx, task, "1")
	require.NoError(t, err)
	require.Nil(t, partial)
	require.NoError(t, st.ReplaceCues(id, track, []store.Cue{{Idx: 0, Text: "Replacement", EndSec: 1}}))
	require.NoError(t, st.ReplaceChunks(id, []store.Chunk{{StartCueIdx: 0, EndCueIdx: 0, Text: "Replacement"}}))
	current, err := st.BeginReactionPass(ctx, task, "1")
	require.NoError(t, err)
	require.NotEqual(t, p.ID, current.ID)
	ok, err = st.SaveReactions(ctx, p, 2, []store.Reaction{{Idx: 1, Tag: "clapping", Source: "visual"}})
	require.NoError(t, err)
	require.False(t, ok)
}

func TestModelFailures(t *testing.T) {
	require.NoError(t, Models{}.Validate())
	require.Error(t, Models{Text: "test", URL: "file:///tmp"}.Validate())
	for _, s := range []string{"{}", "hello", `{"reactions":null}`} {
		_, err := parse(s, 0, 1, "model")
		require.Error(t, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		http.Error(rw, "private", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	st, _ := library(t, "[applause]")
	w := Worker{Store: st, Models: Models{URL: srv.URL, Text: "test"}}
	runStage(t, w, "rules")
	job := store.Job{Payload: `{"mediaId":1,"stage":"text"}`}
	err := w.Handle(t.Context(), &job, func(float64) {})
	require.ErrorContains(t, err, "503")
	require.NotContains(t, err.Error(), "private")
	last, err := w.enqueue(t.Context(), 0)
	require.NoError(t, err)
	require.Zero(t, last)
	w.Models.Text = ""
	require.NoError(t, w.Handle(t.Context(), &job, nil))
	w.Models.Vision = "test"
	w.Storyboard = func(context.Context, int64, float64, float64) ([]byte, error) { return nil, errors.New("decode") }
	job.Payload = `{"mediaId":1,"stage":"vision"}`
	require.ErrorContains(t, w.Handle(t.Context(), &job, nil), "decode")
}
