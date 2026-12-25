package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"quipster/internal/editing"
	"quipster/internal/jobs"
	"quipster/internal/reactions"
	"quipster/internal/store"
)

// TestReactionVisionWiring exercises the actual gated FFmpeg storyboard
// path, with a local chat stub standing in for an optional vision model.
func TestReactionVisionWiring(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	t.Setenv("FFMPEG_BIN", "ffmpeg")
	path := filepath.Join(t.TempDir(), "clip.mp4")
	//nolint:gosec // The only variable argument is a test-owned temporary output path.
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=blue:s=160x90:d=3:r=24", "-c:v", "libx264", path)
	data, err := cmd.CombinedOutput()
	require.NoError(t, err, string(data))
	st := openStore(t)
	id, _, err := st.UpsertMedia(path, "mp4", 123, 1, "Clip", 0, 0, 0, "")
	require.NoError(t, err)
	track, err := st.ReplaceTrack(id, &store.SubtitleTrack{Source: "sidecar"})
	require.NoError(t, err)
	require.NoError(t, st.ReplaceCues(id, track, []store.Cue{{Idx: 0, Text: "[applause]", StartSec: 1, EndSec: 2}}))
	require.NoError(t, st.ReplaceChunks(id, []store.Chunk{{StartCueIdx: 0, EndCueIdx: 0, Text: "[applause]"}}))
	require.NoError(t, st.SetMediaStatus(id, "indexed", ""))
	p, err := st.BeginReactionPass(t.Context(), store.ReactionTask{Stage: "rules", MediaID: id}, "v1")
	require.NoError(t, err)
	ok, err := st.SaveReactions(t.Context(), p, 1, []store.Reaction{{Tag: "clapping", Source: "caption", Idx: 0}})
	require.NoError(t, err)
	require.True(t, ok)
	srv := httptest.NewServer(http.HandlerFunc(serveVision))
	defer srv.Close()
	t.Setenv("REACTIONS_URL", "")
	t.Setenv("REACTIONS_VISION_MODEL", "")
	t.Setenv("REACTIONS_TEXT_MODEL", "")
	t.Setenv("REACTIONS_API_KEY", "")
	ctx, cancel := context.WithCancel(t.Context())
	runner := jobs.NewRunner(st, "test")
	defer runner.Stop()
	defer cancel()
	_, err = (reactions.Settings{Store: st}).Save(reactions.ModelUpdate{ModelConfig: reactions.ModelConfig{URL: srv.URL, Vision: "test-vision", Enabled: true}})
	require.NoError(t, err)
	registerReactions(ctx, runner, st, func() *editing.Service { return editing.New(st, nil, nil, "", "") }, jobs.NewGate(runner))
	require.Eventually(t, func() bool {
		rows, _, searchErr := st.SearchReactions("clapping", "", 0, 1)
		return searchErr == nil && len(rows) == 1 && rows[0].Source == "visual"
	}, 10*time.Second, 50*time.Millisecond)
}

func serveVision(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []struct{ Content json.RawMessage }
	}
	var parts []struct {
		Image struct{ URL string } `json:"image_url"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) != 2 || json.Unmarshal(req.Messages[1].Content, &parts) != nil || len(parts) != 1 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(parts[0].Image.URL, "data:image/jpeg;base64,"))
	config, decodeErr := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil || decodeErr != nil || config.Width != 960 || config.Height != 400 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": `{"reactions":[{"idx":0,"tags":["clapping"]}]}`}}}}); err != nil {
		http.Error(w, "response failed", http.StatusInternalServerError)
	}
}
