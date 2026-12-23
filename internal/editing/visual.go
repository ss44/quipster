package editing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"

	"quipster/internal/probe"
	"quipster/internal/store"
)

// BoardRequest selects a bounded contact sheet.
type BoardRequest struct {
	Layout string `json:"layout,omitempty" jsonschema:"contact_sheet"`
	Selection
	Count int `json:"frameCount,omitempty" jsonschema:"1 to 12, default 6"`
}

// Board maps row-major samples to requested source times.
type Board struct {
	Times   []float64 `json:"timesSec"`
	Columns int       `json:"columns"`
}

// frames avoids the normal thumbnail cache's five-second buckets. The fps
// filter rounds to nearest, so each sample represents the interval midpoint.
func (s *Service) frames(ctx context.Context, sel Selection, w, h, n int) ([]byte, error) {
	select {
	case s.analysis <- struct{}{}:
		defer func() { <-s.analysis }()
	default:
		return nil, errors.New("RENDER_BUSY: retry in 2 seconds")
	}
	m, err := s.media(sel.MediaID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	filter := fmt.Sprintf("fps=%.8f,scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2", float64(n)/(sel.End-sel.Start), w, h, w, h)
	//nolint:gosec // No client filter strings or paths. Frame count and dimensions are bounded.
	cmd := exec.CommandContext(ctx, probe.FfmpegBin(), "-v", "error", "-ss", fmt.Sprintf("%.3f", sel.Start), "-t", fmt.Sprintf("%.3f", sel.End-sel.Start), "-i", m.Path, "-map", "0:v:0", "-vf", filter, "-frames:v", strconv.Itoa(n), "-pix_fmt", "rgba", "-threads", "1", "-f", "rawvideo", "pipe:1")
	data, err := cmd.Output()
	if err != nil || len(data) < w*h*4 {
		return nil, errors.New("FRAME_DECODE_FAILED")
	}
	return data, nil
}

// Storyboard renders a timestamped JPEG without persisting source images.
func (s *Service) Storyboard(ctx context.Context, in BoardRequest) (Board, []byte, error) {
	const w, h = 320, 180
	sel, err := s.resolve(in.Selection, 60)
	if err != nil {
		return Board{}, nil, err
	}
	if in.Count == 0 {
		in.Count = 6
	}
	if in.Count < 1 || in.Count > 12 || in.Layout != "" && in.Layout != "contact_sheet" {
		return Board{}, nil, errors.New("INVALID_STORYBOARD")
	}
	data, err := s.frames(ctx, sel, w, h, in.Count)
	if err != nil {
		return Board{}, nil, err
	}
	n := len(data) / (w * h * 4)
	cols := min(n, 3)
	board := Board{Columns: cols, Times: make([]float64, n)}
	sheet := image.NewRGBA(image.Rect(0, 0, cols*w, ((n+cols-1)/cols)*(h+20)))
	draw.Draw(sheet, sheet.Bounds(), image.Black, image.Point{}, draw.Src)
	for i := range n {
		t := round(sel.Start + (float64(i)+0.5)*(sel.End-sel.Start)/float64(in.Count))
		board.Times[i] = t
		frame := &image.RGBA{Pix: data[i*w*h*4:], Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
		x, y := i%cols*w, i/cols*(h+20)
		draw.Draw(sheet, image.Rect(x, y, x+w, y+h), frame, image.Point{}, draw.Src)
		d := font.Drawer{Dst: sheet, Src: image.White, Face: basicfont.Face7x13, Dot: fixed.P(x+5, y+h+14)}
		d.DrawString(stamp(t, "vtt"))
	}
	var buf bytes.Buffer
	err = jpeg.Encode(&buf, sheet, nil)
	return board, buf.Bytes(), err
}

// Annotation adds observations from a client inspecting a storyboard.
type Annotation struct {
	Tags string  `json:"tags" jsonschema:"Visual description, reaction or emotion observed at timeSec"`
	Time float64 `json:"timeSec"`
}

// Analysis selects a source window for opt-in shot indexing.
type Analysis struct {
	Labels []Annotation `json:"labels,omitempty" jsonschema:"Optional client visual observations at absolute source times"`
	Selection
}

// Shot represents a bounded visual interval with its evidence.
type Shot struct {
	Tags    string  `json:"tags"`
	MediaID int64   `json:"mediaId"`
	Start   float64 `json:"startSec"`
	End     float64 `json:"endSec"`
}

// Shots contains indexed results.
type Shots struct {
	Items []Shot `json:"shots"`
}

// Index detects coarse cuts at four samples per second. No scan, external
// model or background pass is required. Client observations are kept private.
func (s *Service) Index(ctx context.Context, owner string, in Analysis) (Shots, error) {
	sel, err := s.resolve(in.Selection, 60)
	if err != nil {
		return Shots{}, err
	}
	if len(in.Labels) > 32 {
		return Shots{}, errors.New("TOO_MANY_LABELS")
	}
	for _, l := range in.Labels {
		if len(l.Tags) > 200 || l.Time < sel.Start || l.Time >= sel.End {
			return Shots{}, errors.New("INVALID_ANNOTATION")
		}
	}
	m, err := s.media(sel.MediaID)
	if err != nil {
		return Shots{}, err
	}
	n := int(math.Ceil((sel.End - sel.Start) * 4))
	data, err := s.frames(ctx, sel, 48, 28, n)
	if err != nil {
		return Shots{}, err
	}
	cues, err := s.st.CueWindow(sel.MediaID, sel.Start, sel.End, 501)
	if err != nil || len(cues) > 500 {
		return Shots{}, errors.New("DENSE_CUES: request a shorter interval")
	}
	shots := detect(data, sel, n, in.Labels, cues)
	err = s.st.IndexShots(ctx, owner, sel.MediaID, m.Mtime, ms(sel.Start), ms(sel.End), shots)
	if err != nil {
		return Shots{}, errors.New("INDEX_FAILED")
	}
	return publicShots(shots), nil
}

func ms(t float64) int64 { return int64(math.Round(t * 1000)) }

func detect(data []byte, sel Selection, n int, labels []Annotation, cues []store.Cue) []store.Shot {
	const size = 48 * 28 * 4
	start := sel.Start
	first := 0
	shots := []store.Shot{}
	for i := 1; i <= len(data)/size; i++ {
		end := sel.End
		if i < len(data)/size {
			if difference(data[(i-1)*size:i*size], data[i*size:(i+1)*size]) < 38 {
				continue
			}
			end = round(sel.Start + (sel.End-sel.Start)*float64(i)/float64(n))
		}
		tags := descriptors(data[first*size:i*size], start, end, labels, cues)
		shots = append(shots, store.Shot{MediaID: sel.MediaID, StartMs: ms(start), EndMs: ms(end), Tags: tags})
		start, first = end, i
	}
	return shots
}

// difference measures mean absolute RGB change between adjacent samples.
func difference(a, b []byte) float64 {
	var sum float64
	for i := range a {
		if i%4 != 3 {
			sum += math.Abs(float64(a[i]) - float64(b[i]))
		}
	}
	return sum * 4 / (float64(len(a)) * 3)
}

func descriptors(data []byte, start, end float64, labels []Annotation, cues []store.Cue) string {
	rgb := [3]int{}
	for i := 0; i < len(data); i += 4 {
		for j := range 3 {
			rgb[j] += int(data[i+j])
		}
	}
	intensity := (rgb[0] + rgb[1] + rgb[2]) / (len(data) / 4 * 3)
	tags := []string{}
	switch {
	case intensity < 65:
		tags = append(tags, "dark")
	case intensity > 160:
		tags = append(tags, "bright")
	default:
		tags = append(tags, "midtone")
	}
	switch {
	case rgb[0] > rgb[2]*12/10:
		tags = append(tags, "warm")
	case rgb[2] > rgb[0]*12/10:
		tags = append(tags, "cool")
	}
	if evidence := cueEvidence(cues, start, end); evidence != "" {
		tags = append(tags, evidence)
	}
	for _, l := range labels {
		if l.Time >= start && l.Time < end {
			tags = append(tags, "client: "+l.Tags)
		}
	}
	return strings.Join(tags, ", ")
}

// Only explicit stage directions are evidence of an audible reaction. A line
// mentioning laughter or crying is insufficient, as is a subtitle gap.
var reactionDirection = regexp.MustCompile(`(?i)[\[(][^\])]{0,60}\b(laugh(?:s|ing|ter)?|chuckl(?:es|ing)|gasps?|gasping|sighs?|sighing|sobs?|sobbing|crying|cries|screams?|screaming|cheering|applause)\b[^\])]{0,60}[\])]`)

func cueEvidence(cues []store.Cue, start, end float64) string {
	evidence := "no-cues"
	for _, c := range cues {
		if c.StartSec >= end || c.EndSec <= start {
			continue
		}
		evidence = ""
		if match := reactionDirection.FindStringSubmatch(c.Text); len(match) > 1 {
			return "caption reaction: " + strings.ToLower(match[1])
		}
	}
	return evidence
}

// ShotFilter matches visual descriptors or client-provided emotion labels.
type ShotFilter struct {
	Query   string `json:"query,omitempty"`
	MediaID int64  `json:"mediaId,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

// FindShots supports retrieval of labeled reactions and unlabeled intervals
// without subtitles for visual review. Absence of cues is only a candidate.
func (s *Service) FindShots(ctx context.Context, owner string, f ShotFilter, reactions bool) (Shots, error) {
	if f.Limit <= 0 {
		f.Limit = 10
	}
	rows, err := s.st.SearchShots(ctx, owner, f.MediaID, f.Query, min(30, f.Limit), reactions && f.Query == "")
	if err != nil {
		return Shots{}, errors.New("SHOT_SEARCH_UNAVAILABLE")
	}
	return publicShots(rows), nil
}

func publicShots(rows []store.Shot) Shots {
	out := Shots{Items: make([]Shot, len(rows))}
	for i, r := range rows {
		out.Items[i] = Shot{MediaID: r.MediaID, Start: float64(r.StartMs) / 1000, End: float64(r.EndMs) / 1000, Tags: r.Tags}
	}
	return out
}
