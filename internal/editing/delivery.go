package editing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"quipster/internal/probe"
	"quipster/internal/store"
)

// Technical reports measurements from the rendered file, never guesses from
// the source profile. Missing values indicate unavailable probe information.
type Technical struct {
	FrameRate  string  `json:"frameRate,omitempty"`
	VideoCodec string  `json:"videoCodec,omitempty"`
	AudioCodec string  `json:"audioCodec,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	Duration   float64 `json:"durationSec,omitempty"`
}

func inspect(ctx context.Context, path string) Technical {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var raw struct {
		Format  struct{ Duration string }
		Streams []struct {
			Codec         string `json:"codec_name"`
			Type          string `json:"codec_type"`
			Rate          string `json:"avg_frame_rate"`
			Width, Height int
		}
	}
	//nolint:gosec // Fixed ffprobe switches and server-owned cache path.
	data, err := exec.CommandContext(ctx, probe.FfprobeBin(), "-v", "error", "-show_entries", "format=duration:stream=codec_name,codec_type,avg_frame_rate,width,height", "-of", "json", path).Output()
	if err != nil || json.Unmarshal(data, &raw) != nil {
		return Technical{}
	}
	var t Technical
	if duration, parseErr := strconv.ParseFloat(raw.Format.Duration, 64); parseErr == nil {
		t.Duration = duration
	}
	for _, st := range raw.Streams {
		switch st.Type {
		case "video":
			t.Width, t.Height, t.FrameRate, t.VideoCodec = st.Width, st.Height, st.Rate, st.Codec
		case "audio":
			t.AudioCodec = st.Codec
		}
	}
	return t
}

var mediaTypes = map[string]string{".mp4": "video/mp4", ".mkv": "video/x-matroska", ".gif": "image/gif", ".mov": "video/quicktime", ".wav": "audio/wav"}

func (s *Service) describe(ctx context.Context, a *Asset, e *store.CacheEntry) {
	a.Technical = s.metadata(ctx, e)
	ext := filepath.Ext(e.Path)
	a.MIME, a.Size = mediaTypes[ext], e.Bytes
	a.Filename = "clip-" + a.AssetID + ext
	a.Expires = time.Now().Add(15 * time.Minute).Unix()
	path := downloadPath(a.AssetID, a.Source.MediaID, a.Expires)
	a.DownloadURL = s.base + path + "&sig=" + s.signature(path)
}

func (s *Service) signature(path string) string {
	h := hmac.New(sha256.New, []byte(s.secret))
	h.Write([]byte(path))
	return hex.EncodeToString(h.Sum(nil))
}

// OpenDownload verifies that a link grants access to this particular render
// and that the source is still active. The caller owns the returned file.
func (s *Service) OpenDownload(key string, id, expires int64, sig string) (*os.File, string, error) {
	path := downloadPath(key, id, expires)
	if len(key) != 32 || expires <= time.Now().Unix() || !hmac.Equal([]byte(sig), []byte(s.signature(path))) {
		return nil, "", os.ErrNotExist
	}
	if _, err := s.media(id); err != nil {
		return nil, "", os.ErrNotExist
	}
	e, err := s.clips.Cached(key)
	if err != nil || e == nil || e.Kind != "clip" {
		return nil, "", os.ErrNotExist
	}
	f, err := os.Open(e.Path) //nolint:gosec // server-owned clip cache entry
	if err != nil {
		return nil, "", os.ErrNotExist
	}
	s.clips.Touch(key)
	return f, mediaTypes[filepath.Ext(e.Path)], nil
}

func downloadPath(key string, id, expires int64) string {
	return fmt.Sprintf("/api/edit-assets/%s?media=%d&expires=%d", key, id, expires)
}

// Export copies an entire ready manifest to a fresh directory in the configured
// root. Editors resolve the returned relative names on their own mount.
func (s *Service) Export(ctx context.Context, owner, id string) (string, error) {
	if s.workspace == "" {
		return "", errors.New("WORKSPACE_DISABLED")
	}
	b, err := s.Status(ctx, owner, StatusRequest{BatchID: id})
	if err != nil || b.Status != "ready" {
		return "", errors.New("BATCH_NOT_READY")
	}
	root, err := os.OpenRoot(s.workspace)
	if err != nil {
		return "", errors.New("WORKSPACE_UNAVAILABLE")
	}
	defer root.Close() //nolint:errcheck // no buffered writes
	dir := "edit-" + id
	if root.Mkdir(dir, 0o750) != nil {
		return "", errors.New("EXPORT_EXISTS_OR_UNAVAILABLE")
	}
	if s.writeFiles(ctx, root, dir, b) != nil {
		if cleanupErr := root.RemoveAll(dir); cleanupErr != nil {
			return "", errors.New("EXPORT_CLEANUP_FAILED")
		}
		return "", errors.New("EXPORT_FAILED")
	}
	return dir, nil
}

func (s *Service) writeFiles(ctx context.Context, root *os.Root, dir string, b Batch) error {
	seen := map[string]bool{}
	for _, a := range b.Assets {
		if seen[a.AssetID] {
			continue
		}
		seen[a.AssetID] = true
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e, err := s.clips.Cached(a.AssetID)
		if err != nil || e == nil {
			return errors.New("asset expired")
		}
		name := filepath.Join(dir, a.Filename)
		if err = copyAsset(root, name, e.Path); err != nil {
			return err
		}
		if a.SRT != "" {
			if err = root.WriteFile(strings.TrimSuffix(name, filepath.Ext(name))+".srt", []byte(a.SRT), 0o640); err != nil {
				return err
			}
		}
	}
	data, err := timeline(b)
	if err != nil {
		return err
	}
	return root.WriteFile(filepath.Join(dir, "edit.otio"), data, 0o640)
}

func copyAsset(root *os.Root, name, path string) error {
	src, err := os.Open(path) //nolint:gosec // source comes from clip cache
	if err != nil {
		return err
	}
	defer src.Close() //nolint:errcheck // read only
	dst, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return errors.Join(err, dst.Close())
}

// Bound probe concurrency independently of the number of polling clients.
// The file's modification time invalidates measurements after a re-render.
func (s *Service) metadata(ctx context.Context, e *store.CacheEntry) Technical {
	stat, err := os.Stat(e.Path)
	if err != nil {
		return Technical{}
	}
	key := fmt.Sprintf("%s-%d", e.CacheKey, stat.ModTime().UnixNano())
	s.mu.Lock()
	t, ok := s.probes[key]
	s.mu.Unlock()
	if ok {
		return t
	}
	select {
	case s.probeSlot <- struct{}{}:
		defer func() { <-s.probeSlot }()
	case <-ctx.Done():
		return Technical{}
	}
	t = inspect(ctx, e.Path)
	if ctx.Err() != nil {
		return t
	}
	s.mu.Lock()
	if len(s.probes) >= 512 {
		clear(s.probes)
	}
	s.probes[key] = t
	s.mu.Unlock()
	return t
}
