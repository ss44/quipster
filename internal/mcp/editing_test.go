package mcp

import (
	"bytes"
	"encoding/json"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"quipster/internal/api"
	"quipster/internal/clips"
	"quipster/internal/editing"
	"quipster/internal/indexer"
	"quipster/internal/store"
)

func TestEditingDiscovery(t *testing.T) {
	fx := newFixture(t)
	read := connect(t, fx.srv, "reader", "read")
	names := toolNames(t, read)
	for _, name := range []string{"clip_from_quote", "get_storyboard", "index_visual_scenes", "get_clip_status", "export_workspace"} {
		require.False(t, names[name])
	}
	c := structured[editing.Capabilities](t, callTool(t, read, "get_capabilities", map[string]any{}))
	require.False(t, c.CanClip)
	require.Equal(t, []string{"keyword", "reactions"}, c.SearchModes)
	a, b := indexer.DocID(fx.id, 0, 1), indexer.DocID(fx.id, 2, 3)
	fx.fake.hits = []map[string]any{{"id": a, "_rankingScore": 0.8}, {"id": b, "_rankingScore": 0.6}}
	fx.fake.total, fx.fake.pages = 2, 2
	res := structured[editing.Results](t, callTool(t, read, "find_clips", map[string]any{"query": "hello", "mode": "hybrid", "maxPerEpisode": 1, "season": 1, "episode": 1, "kind": "episode", "minScore": 0.7, "includeContext": true}))
	require.Len(t, res.Hits, 1)
	require.Len(t, res.Hits[0].After, 1)
	require.Equal(t, 2, res.NextPage)
	require.Equal(t, "keyword", res.Mode)
	require.InDelta(t, .8, res.Hits[0].Score, .001)
	res = structured[editing.Results](t, callTool(t, read, "find_similar_clips", cutRequest{ChunkID: a}))
	require.Len(t, res.Hits, 1)
	require.Equal(t, b, res.Hits[0].ChunkID)
	for _, f := range []editing.Filter{{Exact: true}, {Kind: "movie"}, {ExcludeMedia: []int64{fx.id}}, {MinHeight: 720}, {MaxDuration: 1}, {MinGap: .5}, {Season: 2}, {Title: "other"}} {
		f.Query = "missing"
		require.Empty(t, structured[editing.Results](t, callTool(t, read, "find_clips", f)).Hits)
	}
	cut := structured[editing.Cut](t, callTool(t, read, "suggest_cut_points", cutRequest{ChunkID: a}))
	require.Equal(t, 2.0, cut.End)
	caption := editing.CaptionRequest{Selection: editing.Selection{MediaID: fx.id, Start: 1.25, End: 2.625}}
	transcript := structured[editing.Transcript](t, callTool(t, read, "get_transcript", caption.Selection))
	require.Len(t, transcript.Cues, 2)
	require.Equal(t, 1.25, transcript.Cues[0].Start)
	require.Equal(t, 2.625, transcript.Cues[1].End)
	for _, format := range []string{"srt", "vtt", "json"} {
		caption.Format = format
		out := structured[editing.Transcript](t, callTool(t, read, "export_subtitles", caption))
		switch format {
		case "srt":
			require.Contains(t, out.Content, "00:00:00,750 --> 00:00:01,375")
		case "vtt":
			require.Contains(t, out.Content, "WEBVTT\n\n1\n00:00:00.000 --> 00:00:00.750")
		case "json":
			require.Equal(t, 1.375, out.Cues[1].End)
		}
	}
}

func TestEditingBatchLifecycle(t *testing.T) {
	fx := newFixture(t)
	root := t.TempDir()
	deps := fx.deps()
	deps.Editor = editing.New(fx.st, deps.Clips, deps.Search, "https://media.example.test", root)
	srv := New(deps, Config{})
	cs := connect(t, srv, "owner", "clip+export")
	other := connect(t, srv, "other", "admin")
	require.False(t, toolNames(t, other)["export_workspace"])
	c := structured[editing.Capabilities](t, callTool(t, cs, "get_capabilities", map[string]any{}))
	require.True(t, c.CanExport && c.AbsoluteURLs)
	pr, err := cs.GetPrompt(t.Context(), &sdk.GetPromptParams{Name: "prepare_video_edit", Arguments: map[string]string{"brief": "a short sequence"}})
	require.NoError(t, err)
	require.NotEmpty(t, pr.Messages)
	require.Contains(t, c.Presets, "prores")
	coll := editing.Collection{Name: "open", Clips: []editing.Selection{{ChunkID: indexer.DocID(fx.id, 0, 1), Pre: 400, Post: 250, Label: "first"}, {MediaID: fx.id, End: 2.25, Label: "repeat"}}}
	callTool(t, cs, "save_clip_collection", coll)
	require.Equal(t, coll, structured[editing.Collection](t, callTool(t, cs, "get_clip_collection", collectionRef{"open"})))
	require.Equal(t, []string{"open"}, structured[collectionList](t, callTool(t, cs, "list_clip_collections", collectionPage{})).Names)
	callToolErr(t, other, "get_clip_collection", collectionRef{"open"})
	draft := structured[timelineResult](t, callTool(t, cs, "export_timeline", editing.BatchRequest{Collection: "open"}))
	require.True(t, json.Valid([]byte(draft.OTIO)))
	b := structured[editing.Batch](t, callTool(t, cs, "prepare_edit_assets", editing.BatchRequest{Collection: "open", Subtitles: true}))
	require.Equal(t, "pending", b.Status)
	require.Equal(t, b.Assets[0].JobID, b.Assets[1].JobID)
	require.Equal(t, 2.25, b.Assets[0].Source.End)
	ref := batchRef{b.ID}
	callToolErr(t, cs, "export_timeline", ref)
	callToolErr(t, other, "get_clip_status", ref)
	require.NoError(t, fx.deps().Clips.RegisterRendered(b.Assets[0].AssetID, "mp4", strings.NewReader("clipdata")))
	b = structured[editing.Batch](t, callTool(t, cs, "get_clip_status", ref))
	require.Equal(t, "ready", b.Status)
	a := b.Assets[0]
	require.Contains(t, a.SRT, "cue text")
	require.True(t, strings.HasPrefix(a.DownloadURL, "https://media.example.test/api/edit-assets/"))
	require.Equal(t, "video/mp4", a.MIME)
	handler := api.Router(api.Deps{EditAssets: deps.Editor, MCP: srv.HTTPHandler()})
	request := func(url string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Range", "bytes=0-3")
		handler.ServeHTTP(rec, req)
		return rec
	}
	require.Equal(t, "clip", request(a.DownloadURL).Body.String())
	require.Equal(t, 404, request(a.DownloadURL+"x").Code)
	require.Equal(t, 404, request(strings.Replace(a.DownloadURL, "media=", "media=9", 1)).Code)
	seq := structured[timelineResult](t, callTool(t, cs, "export_timeline", ref))
	require.True(t, json.Valid([]byte(seq.OTIO)))
	require.Contains(t, seq.OTIO, "Timeline.1")
	require.NotContains(t, seq.OTIO, "sig=")
	dir := structured[workspaceResult](t, callTool(t, cs, "export_workspace", ref))
	require.FileExists(t, filepath.Join(root, dir.Directory, "edit.otio"))
	require.FileExists(t, filepath.Join(root, dir.Directory, strings.TrimSuffix(a.Filename, ".mp4")+".srt"))
	callToolErr(t, cs, "export_workspace", ref)
	require.NoError(t, fx.st.DeleteCacheEntry(a.AssetID))
	require.NoError(t, fx.st.FinishJob(a.JobID, "done", ""))
	require.Equal(t, "expired", structured[editing.Batch](t, callTool(t, cs, "get_clip_status", ref)).Assets[0].Status)
	require.Equal(t, 404, request(a.DownloadURL).Code)
}

func TestEditingFailures(t *testing.T) {
	fx := newFixture(t)
	cs := connect(t, fx.srv, "c", "clip")
	for _, r := range []editing.BatchRequest{{}, {Clips: make([]editing.Selection, 21)}, {Preset: "unknown"}, {Collection: "none"}} {
		callToolErr(t, cs, "prepare_edit_assets", r)
	}
	b := structured[editing.Batch](t, callTool(t, cs, "clip_from_quote", quoteClip{ChunkID: indexer.DocID(fx.id, 0, 1)}))
	id := b.Assets[0].JobID
	require.NoError(t, fx.st.FinishJob(id, "error", "/secret/path"))
	status := structured[editing.Batch](t, callTool(t, cs, "get_clip_status", editing.StatusRequest{JobID: id}))
	require.Equal(t, "RENDER_FAILED", status.Assets[0].Code)
	b = structured[editing.Batch](t, callTool(t, cs, "prepare_edit_assets", editing.BatchRequest{Preset: "gif", Clips: []editing.Selection{{ChunkID: "bad"}, {MediaID: fx.id, End: 20}, {MediaID: fx.id, End: 2, Pre: -1}, {MediaID: fx.id, End: 2, ChunkID: "bad"}}}))
	require.Equal(t, "failed", b.Status)
	require.Equal(t, "CLIP_TOO_LONG", b.Assets[1].Code)
	callToolErr(t, cs, "get_storyboard", editing.BoardRequest{Selection: editing.Selection{MediaID: fx.id, End: 3}, Count: 13})
	callToolErr(t, cs, "get_transcript", editing.Selection{MediaID: fx.id, End: 301})
	callToolErr(t, cs, "export_subtitles", editing.CaptionRequest{Selection: editing.Selection{MediaID: fx.id, End: 2}, Format: "txt"})
}

func realMedia(t *testing.T, fx *fixture) int64 {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("FFmpeg integration binaries missing")
		}
	}
	t.Setenv("FFMPEG_BIN", "ffmpeg")
	t.Setenv("FFPROBE_BIN", "ffprobe")
	path := filepath.Join(t.TempDir(), "colors.mp4")
	//nolint:gosec // fixed synthetic sources and a test-owned output directory
	data, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=red:s=160x90:d=1:r=24", "-f", "lavfi", "-i", "color=blue:s=160x90:d=1:r=24", "-f", "lavfi", "-i", "sine=duration=2", "-filter_complex", "[0:v][1:v]concat=n=2:v=1:a=0[v]", "-map", "[v]", "-map", "2:a", "-c:v", "libx264", "-c:a", "aac", path).CombinedOutput()
	require.NoError(t, err, string(data))
	id, _, err := fx.st.UpsertMedia(path, "mp4", 1000, 1, "Colors", 2025, 0, 0, "")
	require.NoError(t, err)
	require.NoError(t, fx.st.UpdateMediaProbe(id, 2, 160, 90, "h264", "aac", "mp4", 0, 0, "en"))
	return id
}

func TestEditingVisualRoundTrip(t *testing.T) {
	fx := newFixture(t)
	id := realMedia(t, fx)
	cs := connect(t, fx.srv, "c", "clip")
	track, err := fx.st.ReplaceTrack(id, &store.SubtitleTrack{Lang: "en", Source: "embedded"})
	require.NoError(t, err)
	require.NoError(t, fx.st.ReplaceCues(id, track, []store.Cue{{Idx: 0, Text: "Test audio", StartSec: 0.2, EndSec: 0.8}}))
	require.NoError(t, fx.st.ReplaceChunks(id, []store.Chunk{{Text: "Test audio", StartCueIdx: 0, EndCueIdx: 0}}))
	analyze := cutRequest{ChunkID: indexer.DocID(id, 0, 0), AnalyzeAudio: true}
	callToolErr(t, connect(t, fx.srv, "viewer", "read"), "suggest_cut_points", analyze)
	checked := structured[editing.Cut](t, callTool(t, cs, "suggest_cut_points", analyze))
	require.True(t, checked.AudioChecked)
	require.False(t, checked.QuietIn)
	sel := editing.Selection{MediaID: id, End: 2}
	res := callTool(t, cs, "get_storyboard", editing.BoardRequest{Selection: sel, Count: 4})
	board := structured[editing.Board](t, res)
	require.Len(t, board.Times, 4)
	img, ok := res.Content[0].(*sdk.ImageContent)
	require.True(t, ok)
	sheet, err := jpeg.Decode(bytes.NewReader(img.Data))
	require.NoError(t, err)
	require.Equal(t, 960, sheet.Bounds().Dx())
	shots := structured[editing.Shots](t, callTool(t, cs, "index_visual_scenes", editing.Analysis{Selection: sel, Labels: []editing.Annotation{{Time: 1.5, Tags: "surprised reaction"}}}))
	require.Len(t, shots.Items, 2)
	require.Equal(t, 1.0, shots.Items[1].Start)
	require.Len(t, structured[editing.Shots](t, callTool(t, cs, "find_reaction_shots", editing.ShotFilter{})).Items, 1)
	query := editing.ShotFilter{Query: "surprised", MediaID: id}
	require.Len(t, structured[editing.Shots](t, callTool(t, cs, "search_visual_scenes", query)).Items, 1)
	require.Empty(t, structured[editing.Shots](t, callTool(t, connect(t, fx.srv, "other", "clip"), "search_visual_scenes", query)).Items)
	_, err = fx.st.DB().Exec("UPDATE media_files SET archived=1 WHERE id=?", id)
	require.NoError(t, err)
	require.Empty(t, structured[editing.Shots](t, callTool(t, cs, "search_visual_scenes", query)).Items)
	callToolErr(t, cs, "get_storyboard", sel)
}

func TestEditorProfiles(t *testing.T) {
	fx := newFixture(t)
	id := realMedia(t, fx)
	cs := connect(t, fx.srv, "c", "clip")
	for _, preset := range clips.EditorPresets() {
		t.Run(preset, func(t *testing.T) {
			b := structured[editing.Batch](t, callTool(t, cs, "prepare_edit_assets", editing.BatchRequest{Clips: []editing.Selection{{MediaID: id, Start: .1, End: .45}}, Preset: preset}))
			j, err := fx.st.GetJob(b.Assets[0].JobID)
			require.NoError(t, err)
			require.NotNil(t, j)
			require.NoError(t, fx.deps().Clips.JobHandler()(t.Context(), j, func(float64) {}))
			b = structured[editing.Batch](t, callTool(t, cs, "get_clip_status", batchRef{b.ID}))
			a := b.Assets[0]
			require.Equal(t, "ready", a.Status)
			require.Positive(t, a.Duration)
			switch preset {
			case "prores":
				require.Equal(t, "prores", a.VideoCodec)
			case "audio_only":
				require.Equal(t, "pcm_s16le", a.AudioCodec)
				require.Empty(t, a.VideoCodec)
			case "editor_1080p":
				require.Equal(t, 1920, a.Width)
				require.Equal(t, 1080, a.Height)
			case "square_social":
				require.Equal(t, 1080, a.Width)
				require.Equal(t, 1080, a.Height)
			case "vertical_social":
				require.Equal(t, 1080, a.Width)
				require.Equal(t, 1920, a.Height)
			case "editor_source":
				require.Equal(t, 160, a.Width)
				require.Equal(t, "24/1", a.FrameRate)
			}
		})
	}
}
