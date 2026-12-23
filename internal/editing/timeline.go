package editing

import (
	"context"
	"encoding/json"
	"errors"
	"math"
)

// Timeline exports a portable OTIO sequence referencing adjacent asset files,
// so an edit remains usable after temporary download links expire.
func (s *Service) Timeline(ctx context.Context, owner, id string) (string, error) {
	b, err := s.Status(ctx, owner, StatusRequest{BatchID: id})
	if err != nil || b.Status != "ready" {
		return "", errors.New("BATCH_NOT_READY")
	}
	data, err := timeline(b)
	return string(data), err
}

// Draft builds a cut list without enqueuing work. Relative asset names are
// derived from the same profile and resolved selection that Prepare uses.
func (s *Service) Draft(owner string, in BatchRequest) (string, error) {
	in, err := s.selections(owner, in)
	if err != nil {
		return "", err
	}
	ext := map[string]string{"gif": ".gif", "prores": ".mov", "audio_only": ".wav"}[in.Preset]
	if ext == "" {
		ext = ".mp4"
	}
	b := Batch{ID: "rough cut", Preset: in.Preset, Assets: make([]Asset, len(in.Clips))}
	for i, sel := range in.Clips {
		a, _ := s.renderRequest(sel, in.Preset)
		if a.Code != "" {
			return "", errors.New(a.Code)
		}
		m, mediaErr := s.media(a.Source.MediaID)
		if mediaErr != nil {
			return "", mediaErr
		}
		a.Filename = "clip-" + a.AssetID + ext
		a.AudioCodec = m.AudioCodec
		b.Assets[i] = a
	}
	data, err := timeline(b)
	return string(data), err
}

type object = map[string]any

func otioTime(seconds float64) object {
	return object{"OTIO_SCHEMA": "RationalTime.1", "rate": 1000, "value": math.Round(seconds * 1000)}
}

func timeline(b Batch) ([]byte, error) {
	video, audio := []object{}, []object{}
	for _, a := range b.Assets {
		duration := a.Duration
		if duration <= 0 {
			duration = a.Source.End - a.Source.Start
		}
		span := object{"OTIO_SCHEMA": "TimeRange.1", "start_time": otioTime(0), "duration": otioTime(duration)}
		ref := object{"OTIO_SCHEMA": "ExternalReference.1", "target_url": a.Filename, "available_range": span}
		name := a.Source.Label
		if name == "" {
			name = a.Filename
		}
		item := object{
			"OTIO_SCHEMA": "Clip.2", "name": name, "source_range": span,
			"metadata":                   object{"quipster": a.Source},
			"media_references":           object{"DEFAULT_MEDIA": ref},
			"active_media_reference_key": "DEFAULT_MEDIA",
		}
		if b.Preset != "audio_only" {
			video = append(video, item)
		}
		if a.AudioCodec != "" || b.Preset == "audio_only" {
			audio = append(audio, item)
		} else {
			audio = append(audio, object{"OTIO_SCHEMA": "Gap.1", "source_range": span})
		}
	}
	tracks := []object{}
	if len(video) > 0 {
		tracks = append(tracks, object{"OTIO_SCHEMA": "Track.1", "kind": "Video", "children": video})
	}
	if b.Preset != "gif" {
		tracks = append(tracks, object{"OTIO_SCHEMA": "Track.1", "kind": "Audio", "children": audio})
	}
	return json.Marshal(object{"OTIO_SCHEMA": "Timeline.1", "name": b.ID, "tracks": object{"OTIO_SCHEMA": "Stack.1", "children": tracks}})
}
