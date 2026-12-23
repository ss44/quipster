package editing

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"quipster/internal/search"
)

// Transcript holds either source or clip-relative cue times, in seconds.
type Transcript struct {
	Content  string          `json:"content,omitempty"`
	Format   string          `json:"format"`
	Cues     []search.CueDTO `json:"cues"`
	Relative bool            `json:"relative"`
}

// CaptionRequest selects a timed text output format.
type CaptionRequest struct {
	Format string `json:"format,omitempty" jsonschema:"srt (default) or vtt or json"`
	Selection
}

// Transcript clips every overlapping subtitle to the requested interval.
// Reject oversized results instead of silently losing dialog.
func (s *Service) Transcript(req CaptionRequest, relative bool) (Transcript, error) {
	sel, err := s.resolve(req.Selection, 300)
	if err != nil {
		return Transcript{}, err
	}
	return s.captions(sel, req.Format, relative)
}

func (s *Service) captions(sel Selection, format string, relative bool) (Transcript, error) {
	if format == "" {
		format = "srt"
	}
	if format != "srt" && format != "vtt" && format != "json" {
		return Transcript{}, errors.New("INVALID_CAPTION_FORMAT")
	}
	rows, err := s.st.CueWindow(sel.MediaID, sel.Start, sel.End, 201)
	if err != nil || len(rows) > 200 {
		return Transcript{}, errors.New("TRANSCRIPT_UNAVAILABLE: request a shorter range")
	}
	out := Transcript{Cues: []search.CueDTO{}, Format: format, Relative: relative}
	var b strings.Builder
	if format == "vtt" {
		b.WriteString("WEBVTT\n\n")
	}
	offset := 0.0
	if relative {
		offset = sel.Start
	}
	size := 0
	idx := 0
	for _, c := range rows {
		a, z := round(max(c.StartSec, sel.Start)-offset), round(min(c.EndSec, sel.End)-offset)
		if z <= a {
			continue
		}
		size += len(c.Text)
		if size > 32768 {
			return Transcript{}, errors.New("TRANSCRIPT_TOO_LARGE")
		}
		if format == "json" {
			out.Cues = append(out.Cues, search.CueDTO{Idx: c.Idx, Text: c.Text, Start: a, End: z})
			continue
		}
		idx++
		writeCaption(&b, idx, a, z, c.Text, format)
	}
	out.Content = b.String()
	return out, nil
}

func writeCaption(b *strings.Builder, i int, start, end float64, text, format string) {
	fmt.Fprintf(b, "%d\n%s --> %s\n%s\n\n", i, stamp(start, format), stamp(end, format), text)
}

func stamp(sec float64, format string) string {
	n := int64(math.Round(sec * 1000))
	sep := ","
	if format == "vtt" {
		sep = "."
	}
	return fmt.Sprintf("%02d:%02d:%02d%s%03d", n/3600000, n/60000%60, n/1000%60, sep, n%1000)
}

// Cut suggests dialog-safe handles. Cue gaps do not establish audio silence.
type Cut struct {
	Selection
	Before       float64 `json:"cueGapBeforeSec"`
	After        float64 `json:"cueGapAfterSec"`
	AudioChecked bool    `json:"audioChecked"`
	QuietIn      bool    `json:"quietIn"`
	QuietOut     bool    `json:"quietOut"`
}

// SuggestCut uses up to half of each adjacent subtitle gap, capped at 500 ms.
func (s *Service) SuggestCut(key string) (Cut, error) {
	ch, err := s.chunk(key)
	if err != nil {
		return Cut{}, err
	}
	_, before, after, err := s.st.CuesInRange(ch.MediaFileID, ch.StartCueIdx, ch.EndCueIdx)
	if err != nil {
		return Cut{}, errors.New("CUES_UNAVAILABLE")
	}
	a, z := ch.StartSec, max(0, ch.DurationSec-ch.EndSec)
	if len(before) > 0 {
		a = max(0, a-before[0].EndSec)
	}
	if len(after) > 0 {
		z = max(0, after[0].StartSec-ch.EndSec)
	}
	return Cut{Selection: Selection{MediaID: ch.MediaFileID, Start: round(ch.StartSec - min(a/2, .5)), End: round(ch.EndSec + min(z/2, .5))}, Before: round(a), After: round(z)}, nil
}
