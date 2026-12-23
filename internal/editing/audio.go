package editing

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"quipster/internal/probe"
)

// AudioCut checks at most a second of audio on either side of the quote.
// Never move a cut inside the line, even when there is no quiet interval.
func (s *Service) AudioCut(ctx context.Context, key string) (Cut, error) {
	c, err := s.SuggestCut(key)
	if err != nil {
		return Cut{}, err
	}
	m, err := s.media(c.MediaID)
	if err != nil || m.AudioStreamIndex < 0 {
		return Cut{}, errors.New("AUDIO_UNAVAILABLE")
	}
	select {
	case s.analysis <- struct{}{}:
		defer func() { <-s.analysis }()
	default:
		return Cut{}, errors.New("RENDER_BUSY: retry in 2 seconds")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, edge := range []struct {
		position *float64
		quiet    *bool
		gap      float64
	}{{&c.Start, &c.QuietIn, c.Before}, {&c.End, &c.QuietOut, c.After}} {
		d := min(1, edge.gap)
		if d < 0.08 {
			continue
		}
		start := round(*edge.position - d/2)
		//nolint:gosec // source and stream ordinal come from the probe, switches are fixed
		pcm, decodeErr := exec.CommandContext(ctx, probe.FfmpegBin(), "-v", "error", "-ss", fmt.Sprintf("%.3f", start), "-i", m.Path, "-t", fmt.Sprintf("%.3f", d), "-map", fmt.Sprintf("0:a:%d", m.AudioStreamIndex), "-ac", "1", "-ar", "8000", "-f", "u8", "pipe:1").Output()
		if decodeErr != nil || len(pcm) == 0 {
			return Cut{}, errors.New("AUDIO_UNAVAILABLE")
		}
		c.AudioChecked = true
		if offset, ok := quietPoint(pcm); ok {
			*edge.position = round(start + offset)
			*edge.quiet = true
		}
	}
	return c, nil
}

// quietPoint finds the midpoint of the longest quiet run of at least 80 ms.
// Samples are unsigned 8-bit PCM, centered at 128. The peak threshold is
// deliberately conservative so music or speech retains the cue-based cut.
func quietPoint(pcm []byte) (float64, bool) {
	best, end, n := 0, 0, 0
	for i, v := range pcm {
		if v < 126 || v > 130 {
			n = 0
			continue
		}
		n++
		if n > best {
			best, end = n, i+1
		}
	}
	return float64(end-best/2) / 8000, best >= 640
}
