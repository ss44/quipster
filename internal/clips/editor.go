package clips

import (
	"context"
	"fmt"
	"slices"
)

// EditorPresets lists the fixed profiles supported by queued editing jobs.
func EditorPresets() []string {
	return []string{"editor_1080p", "editor_source", "vertical_social", "square_social", "audio_only", "prores"}
}

// IsEditorPreset distinguishes queued editor exports from legacy stream modes.
func IsEditorPreset(mode string) bool { return slices.Contains(EditorPresets(), mode) }

// editorArgs keeps arbitrary filter graphs and output paths out of client
// control. Social crops deliberately center the image. Landscape exports
// letterbox to retain the full picture, regardless of the source ratio.
func editorArgs(mode, src, base string, start, dur float64, audio int, progress bool) ([]string, string, error) {
	args := []string{"-v", "error", "-y"}
	if progress {
		args = append(args, "-progress", "pipe:1", "-nostats")
	}
	args = append(args, "-ss", fmt.Sprintf("%.3f", start), "-i", src, "-t", fmt.Sprintf("%.3f", dur), "-dn", "-sn", "-map_chapters", "-1", "-map_metadata", "-1")
	if mode == "audio_only" {
		if audio < 0 {
			return nil, "", fmt.Errorf("selected media has no audio")
		}
		return append(args, "-map", fmt.Sprintf("0:a:%d", audio), "-vn", "-c:a", "pcm_s16le", "-ar", "48000", base+".wav"), base + ".wav", nil
	}
	args = append(args, "-map", "0:v:0")
	args = append(args, audioMapArgs(audio)...)
	if mode == "prores" {
		return append(args, "-c:v", "prores_ks", "-profile:v", "2", "-pix_fmt", "yuv422p10le", "-c:a", "pcm_s16le", "-ar", "48000", base+".mov"), base + ".mov", nil
	}
	filter := "pad=ceil(iw/2)*2:ceil(ih/2)*2"
	switch mode {
	case "editor_1080p":
		filter = "scale=1920:1080:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=1920:1080:(ow-iw)/2:(oh-ih)/2,setsar=1"
	case "vertical_social":
		filter = "scale=1080:1920:force_original_aspect_ratio=increase,crop=1080:1920,setsar=1"
	case "square_social":
		filter = "scale=1080:1080:force_original_aspect_ratio=increase,crop=1080:1080,setsar=1"
	}
	return append(args, "-vf", filter, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ar", "48000", "-movflags", "+faststart", base+".mp4"), base + ".mp4", nil
}

func cutEditor(ctx context.Context, mode, src, base string, start, dur float64, audio int, report func(float64)) (string, error) {
	args, path, err := editorArgs(mode, src, base, start, dur, audio, report != nil)
	if err != nil {
		return "", err
	}
	if report != nil {
		err = runFFmpegProgress(ctx, args, dur, report)
	} else {
		err = runFFmpeg(ctx, args)
	}
	if err != nil {
		removePartial(path)
	}
	return path, err
}
