package editing

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"quipster/internal/clips"
	"quipster/internal/indexer"
	"quipster/internal/search"
	"quipster/internal/store"
)

func fixture(t *testing.T) (*Service, int64, string) {
	t.Helper()
	st, err := store.Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	id, _, err := st.UpsertMedia("test.mp4", "mp4", 123, 10, "A", 2024, 0, 0, "")
	require.NoError(t, err)
	require.NoError(t, st.UpdateMediaProbe(id, 10, 1280, 720, "h264", "aac", "mp4", 0, 0, "en"))
	track, err := st.ReplaceTrack(id, &store.SubtitleTrack{Lang: "en", Source: "embedded"})
	require.NoError(t, err)
	require.NoError(t, st.ReplaceCues(id, track, []store.Cue{{Idx: 0, Text: "Before", StartSec: 0, EndSec: 1.5}, {Idx: 1, Text: "Target", StartSec: 2, EndSec: 4}, {Idx: 2, Text: "After", StartSec: 6, EndSec: 9}}))
	require.NoError(t, st.ReplaceChunks(id, []store.Chunk{{Text: "Target", StartCueIdx: 1, EndCueIdx: 1}}))
	svc := clips.New(st, clips.Config{CacheDir: t.TempDir()})
	return New(st, svc, nil, "https://user:secret@host", t.TempDir()), id, indexer.DocID(id, 1, 1)
}

func TestSelectionBoundaries(t *testing.T) {
	s, id, key := fixture(t)
	caps := s.Capabilities(true, true, true)
	require.False(t, caps.AbsoluteURLs)
	require.Contains(t, caps.SearchModes, "hybrid")
	cut, err := s.SuggestCut(key)
	require.NoError(t, err)
	require.Equal(t, 1.75, cut.Start)
	require.Equal(t, 4.5, cut.End)
	for _, sel := range []Selection{{ChunkID: "invalid"}, {ChunkID: "1_98-99"}, {Start: -1, MediaID: id, End: 2}, {MediaID: id, End: 12}, {ChunkID: key, Start: 2}, {MediaID: id, End: .0001}, {ChunkID: key, Post: 5001}, {MediaID: 123, End: 1}} {
		_, err = s.resolve(sel, 30)
		require.Error(t, err)
	}
	_, err = s.resolve(Selection{MediaID: id, End: 4}, 2)
	require.ErrorContains(t, err, "CLIP_TOO_LONG")
	r := CaptionRequest{Selection: Selection{ChunkID: key, Pre: 5000, Post: 5000}}
	sub, err := s.Transcript(r, true)
	require.NoError(t, err)
	require.Contains(t, sub.Content, "00:00:06,000 --> 00:00:09,000")
	r.Selection = Selection{MediaID: id, Start: 3.35, End: 6.125}
	r.Format = "vtt"
	sub, err = s.Transcript(r, true)
	require.NoError(t, err)
	require.Contains(t, sub.Content, "00:00:00.000 --> 00:00:00.650")
	require.Contains(t, sub.Content, "00:00:02.650 --> 00:00:02.775")
	require.Equal(t, "01:01:01,020", stamp(3661.02, "srt"))
	r.Format = "json"
	sub, err = s.Transcript(r, false)
	require.NoError(t, err)
	require.Equal(t, 6.125, sub.Cues[1].End)
}

func TestPrivateExportAndEviction(t *testing.T) {
	s, id, key := fixture(t)
	ctx := t.Context()
	item := Selection{ChunkID: key, Label: "../quote"}
	_, err := s.SaveCollection("a", Collection{Name: "draft", Clips: []Selection{item, item}})
	require.NoError(t, err)
	names, err := s.Collections("a", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"draft"}, names)
	_, err = s.Collection("b", "draft")
	require.Error(t, err)
	draft, err := s.Draft("a", BatchRequest{Collection: "draft"})
	require.NoError(t, err)
	jobs, err := s.st.ListJobs(10)
	require.NoError(t, err)
	require.Empty(t, jobs)
	b, err := s.Prepare(ctx, "a", BatchRequest{Collection: "draft", Subtitles: true})
	require.NoError(t, err)
	require.Equal(t, "pending", b.Status)
	require.Equal(t, b.Assets[0].JobID, b.Assets[1].JobID)
	req := StatusRequest{BatchID: b.ID}
	_, err = s.Status(ctx, "b", req)
	require.Error(t, err)
	_, err = s.Export(ctx, "a", b.ID)
	require.Error(t, err)
	require.NoError(t, s.clips.RegisterRendered(b.Assets[0].AssetID, "mp4", strings.NewReader("video")))
	b, err = s.Status(ctx, "a", req)
	require.NoError(t, err)
	require.Equal(t, "ready", b.Status)
	a := b.Assets[0]
	require.Equal(t, "Target", a.Transcript)
	require.Contains(t, draft, a.Filename)
	require.Contains(t, a.SRT, "00:00:00,000 --> 00:00:02,000")
	link, err := url.Parse(a.DownloadURL)
	require.NoError(t, err)
	sig := link.Query().Get("sig")
	peer := New(s.st, s.clips, nil, "", "")
	download, mime, err := peer.OpenDownload(a.AssetID, id, a.Expires, sig)
	require.NoError(t, err)
	require.NoError(t, download.Close())
	require.Equal(t, "video/mp4", mime)
	_, _, err = s.OpenDownload(a.AssetID, id, a.Expires, sig+"bad")
	require.Error(t, err)
	_, _, err = s.OpenDownload(a.AssetID, id, 1, s.signature(downloadPath(a.AssetID, id, 1)))
	require.Error(t, err)
	dir, err := s.Export(ctx, "a", b.ID)
	require.NoError(t, err)
	file, err := os.ReadFile(filepath.Join(s.workspace, dir, a.Filename)) //nolint:gosec // test workspace and generated filename
	require.NoError(t, err)
	require.Equal(t, "video", string(file))
	otio, err := s.Timeline(ctx, "a", b.ID)
	require.NoError(t, err)
	require.True(t, json.Valid([]byte(otio)))
	require.Equal(t, 2, strings.Count(otio, a.Filename))
	_, err = s.st.DB().Exec("UPDATE media_files SET archived=1 WHERE id=?", id)
	require.NoError(t, err)
	_, _, err = s.OpenDownload(a.AssetID, id, a.Expires, sig)
	require.Error(t, err)
	b, err = s.Status(ctx, "a", req)
	require.NoError(t, err)
	require.Equal(t, "MEDIA_UNAVAILABLE", b.Assets[0].Code)
	require.Less(t, time.Now().Unix(), a.Expires)
}

func TestVisualEvidenceAndIsolation(t *testing.T) {
	s, id, _ := fixture(t)
	const size = 48 * 28 * 4
	data := append(make([]byte, 2*size), bytes.Repeat([]byte{255}, size*2)...)
	sel := Selection{MediaID: id, Start: 3, End: 4}
	shots := detect(data, sel, 4, []Annotation{{Time: 3.6, Tags: "smile"}}, []store.Cue{{StartSec: 3, EndSec: 3.5}})
	require.Len(t, shots, 2)
	require.Equal(t, "dark", shots[0].Tags)
	require.Contains(t, shots[1].Tags, "bright, no-cues, client: smile")
	require.NoError(t, s.st.IndexShots(t.Context(), "owner", id, 10, 3000, 4000, shots))
	out, err := s.FindShots(t.Context(), "owner", ShotFilter{}, true)
	require.NoError(t, err)
	require.Len(t, out.Items, 1)
	require.Equal(t, 3.5, out.Items[0].Start)
	_, err = s.st.DB().Exec("UPDATE media_files SET mtime=mtime+1")
	require.NoError(t, err)
	out, err = s.FindShots(t.Context(), "owner", ShotFilter{MediaID: id, Query: "smile"}, false)
	require.NoError(t, err)
	require.Empty(t, out.Items)
	s.analysis <- struct{}{}
	_, _, err = s.Storyboard(t.Context(), BoardRequest{Selection: sel})
	require.ErrorContains(t, err, "RENDER_BUSY")
	<-s.analysis
	_, err = s.Index(t.Context(), "owner", Analysis{Selection: sel, Labels: []Annotation{{Time: 4}}})
	require.ErrorContains(t, err, "INVALID_ANNOTATION")
}

func TestCandidateScores(t *testing.T) {
	s, id, _ := fixture(t)
	hits := []search.Hit{{Text: "A word", MediaID: id, StartSec: 2, EndSec: 4, Score: .7, Before: []search.CueDTO{{End: 1.5}}, After: []search.CueDTO{{Start: 6}}}}
	f := Filter{Query: "word", Exact: true, MinHeight: 720, Kind: "movie", Limit: 2, Context: true, MaxPerTitle: 1}
	require.Len(t, s.filterHits(f, append(hits, hits...)), 1)
	f.MinGap = .6
	require.Empty(t, s.filterHits(f, hits))
	f.MinGap = 0
	f.MaxDensity = .9
	require.Empty(t, s.filterHits(f, hits))
	f.ExcludeMedia = []int64{id}
	require.Empty(t, s.filterHits(f, hits))
	_, err := s.Find(Filter{Query: "bad", Mode: "bad"}, false)
	require.Error(t, err)
}

func TestQuietPoint(t *testing.T) {
	pcm := append(bytes.Repeat([]byte{255}, 800), bytes.Repeat([]byte{128}, 1600)...)
	offset, found := quietPoint(pcm)
	require.True(t, found)
	require.InDelta(t, 0.2, offset, 0.0001)
	_, found = quietPoint(pcm[:1000])
	require.False(t, found)
}

func TestCaptionReactionEvidence(t *testing.T) {
	for text, want := range map[string]string{"I don't like crying.": "", "[Audience laughs]": "caption reaction: laughs", "(gasps)": "caption reaction: gasps", "[music]": ""} {
		require.Equal(t, want, cueEvidence([]store.Cue{{Text: text, StartSec: 1, EndSec: 2}}, 1, 2))
	}
}
