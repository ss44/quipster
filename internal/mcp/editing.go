package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"quipster/internal/editing"
)

type cutRequest struct {
	ChunkID      string `json:"chunkId"`
	AnalyzeAudio bool   `json:"analyzeAudio,omitempty" jsonschema:"With clip permission, measure quiet audio around each boundary"`
}
type quoteClip struct {
	ChunkID string `json:"chunkId"`
	Preset  string `json:"preset,omitempty"`
	Pre     int    `json:"preRollMs,omitempty"`
	Post    int    `json:"postRollMs,omitempty"`
	Subs    bool   `json:"includeSubtitles,omitempty"`
}
type batchRef struct {
	ID string `json:"batchId"`
}
type collectionRef struct {
	Name string `json:"name"`
}
type collectionPage struct {
	Offset int `json:"offset,omitempty"`
}
type collectionList struct {
	Names []string `json:"names"`
}
type timelineRequest struct {
	ID string `json:"batchId,omitempty"`
	editing.BatchRequest
}
type timelineResult struct {
	OTIO string `json:"otio"`
}
type workspaceResult struct {
	Directory string `json:"directory"`
}

var publicEditCode = regexp.MustCompile(`^[A-Z][A-Z_]+$`)

// editError encodes a stable tool error even for clients that read only the
// MCP text fallback. Unrecognized service failures never disclose raw paths.
func editError(err error) error {
	if err == nil {
		return nil
	}
	code, hint, _ := strings.Cut(err.Error(), ": ")
	if !publicEditCode.MatchString(code) {
		code, hint = "EDIT_UNAVAILABLE", ""
	}
	msg := struct {
		Code  string `json:"errorCode"`
		Hint  string `json:"hint,omitempty"`
		Retry int    `json:"retryAfterMs,omitempty"`
	}{Code: code, Hint: hint}
	switch code {
	case "RENDER_BUSY", "SEARCH_UNAVAILABLE":
		msg.Retry = 2000
	case "INVALID_BATCH_SIZE":
		msg.Hint = "Send 1 to 20 selections"
	case "CLIP_TOO_LONG":
		msg.Hint = "Shorten the interval including handles to the limit from get_capabilities"
	case "BATCH_NOT_READY":
		msg.Hint = "Check get_clip_status for pending or failed items"
	}
	data, marshalErr := json.Marshal(msg)
	if marshalErr != nil {
		return errors.New("EDIT_UNAVAILABLE")
	}
	return errors.New(string(data))
}

func editHandler[I, O any](fn func(context.Context, I) (O, error)) sdk.ToolHandlerFor[I, O] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, in I) (*sdk.CallToolResult, O, error) {
		out, err := fn(ctx, in)
		return nil, out, editError(err)
	}
}

func (s *Server) addEditing(srv *sdk.Server, token, scopes string) {
	e := s.deps.Editor
	canClip := hasScope(scopes, ScopeClip)
	// Publishing to a shared filesystem needs an independent, explicit grant.
	export := slices.Contains(strings.Split(scopes, "+"), "export")
	caps := e.Capabilities(s.deps.Indexer != nil && s.deps.Indexer.EmbedderEnabled(), canClip, export)
	addTool(srv, "get_capabilities", "Discover search modes, export permissions, profiles, duration limits and delivery options for this token.", readOnly(), token, editHandler(func(context.Context, struct{}) (editing.Capabilities, error) {
		return caps, nil
	}))
	addTool(srv, "find_clips", "Search dialog with query and editing filters. One page covers 50 ranked candidates. Follow nextPage for more.", readOnly(), token, editHandler(func(_ context.Context, f editing.Filter) (editing.Results, error) { return e.Find(f, false) }))
	addTool(srv, "find_similar_clips", "Find alternatives from a chunkId, excluding the seed. Semantic search falls back to keyword.", readOnly(), token, editHandler(func(_ context.Context, f editing.Filter) (editing.Results, error) { return e.Find(f, true) }))
	addTool(srv, "get_transcript", "Read source-time cues overlapping a quote or interval. Maximum 300 seconds and 200 cues.", readOnly(), token, editHandler(func(_ context.Context, in editing.Selection) (editing.Transcript, error) {
		return e.Transcript(editing.CaptionRequest{Selection: in, Format: "json"}, false)
	}))
	addTool(srv, "export_subtitles", "Get SRT, VTT or JSON with cue times clipped and rebased to the selection start.", readOnly(), token, editHandler(func(_ context.Context, in editing.CaptionRequest) (editing.Transcript, error) {
		return e.Transcript(in, true)
	}))
	addTool(srv, "suggest_cut_points", "Suggest in/out seconds around a chunk from adjacent subtitle gaps. Gaps may contain audio.", readOnly(), token, editHandler(func(ctx context.Context, in cutRequest) (editing.Cut, error) {
		if in.AnalyzeAudio {
			if !canClip {
				return editing.Cut{}, errors.New("CLIP_SCOPE_REQUIRED")
			}
			return e.AudioCut(ctx, in.ChunkID)
		}
		return e.SuggestCut(in.ChunkID)
	}))
	if canClip {
		s.addAssets(srv, token, caps.CanExport)
		s.addVisual(srv, token)
		addEditPrompt(srv)
	}
}

func (s *Server) addAssets(srv *sdk.Server, token string, export bool) {
	e := s.deps.Editor
	addTool(srv, "clip_from_quote", "Prepare one quote by chunkId. Poll get_clip_status with batchId until ready.", nil, token, editHandler(func(ctx context.Context, in quoteClip) (editing.Batch, error) {
		if in.ChunkID == "" {
			return editing.Batch{}, errors.New("INVALID_CHUNK")
		}
		return e.Prepare(ctx, token, editing.BatchRequest{Clips: []editing.Selection{{ChunkID: in.ChunkID, Pre: in.Pre, Post: in.Post}}, Preset: in.Preset, Subtitles: in.Subs})
	}))
	addTool(srv, "prepare_edit_assets", "Queue ordered clips or a saved collection. Check each asset's status. Poll with batchId and retryAfterMs.", nil, token, editHandler(func(ctx context.Context, in editing.BatchRequest) (editing.Batch, error) {
		return e.Prepare(ctx, token, in)
	}))
	addTool(srv, "get_clip_status", "Poll a batchId or create_clip jobId. Ready results include renewable 15-minute download links.", readOnly(), token, editHandler(func(ctx context.Context, in editing.StatusRequest) (editing.Batch, error) {
		return e.Status(ctx, token, in)
	}))
	addTool(srv, "export_timeline", "Return OpenTimelineIO JSON for a ready batchId or plan a draft from clips or collection without rendering. Save beside the assets.", readOnly(), token, editHandler(func(ctx context.Context, in timelineRequest) (timelineResult, error) {
		if in.ID == "" {
			v, err := e.Draft(token, in.BatchRequest)
			return timelineResult{v}, err
		}
		if len(in.Clips) != 0 || in.Collection != "" || in.Preset != "" {
			return timelineResult{}, errors.New("AMBIGUOUS_SELECTION")
		}
		v, err := e.Timeline(ctx, token, in.ID)
		return timelineResult{v}, err
	}))
	if export {
		addTool(srv, "export_workspace", "Copy a ready batch, sidecars and edit.otio into a new folder under the operator-configured shared root.", nil, token, editHandler(func(ctx context.Context, in batchRef) (workspaceResult, error) {
			v, err := e.Export(ctx, token, in.ID)
			return workspaceResult{v}, err
		}))
	}
	addTool(srv, "save_clip_collection", "Save or replace a named private list of up to 20 selections for later reuse.", nil, token, editHandler(func(_ context.Context, in editing.Collection) (editing.Collection, error) {
		return e.SaveCollection(token, in)
	}))
	addTool(srv, "get_clip_collection", "Retrieve a private collection by name.", readOnly(), token, editHandler(func(_ context.Context, in collectionRef) (editing.Collection, error) {
		return e.Collection(token, in.Name)
	}))
	addTool(srv, "list_clip_collections", "List up to 50 private collection names, most recent first.", readOnly(), token, editHandler(func(_ context.Context, in collectionPage) (collectionList, error) {
		v, err := e.Collections(token, in.Offset)
		return collectionList{v}, err
	}))
}

func (s *Server) addVisual(srv *sdk.Server, token string) {
	e := s.deps.Editor
	addTool(srv, "get_storyboard", "Inspect a JPEG contact sheet of up to 12 timestamped frames over up to 60 seconds.", readOnly(), token, func(ctx context.Context, _ *sdk.CallToolRequest, in editing.BoardRequest) (*sdk.CallToolResult, editing.Board, error) {
		board, jpg, err := e.Storyboard(ctx, in)
		if err != nil {
			return nil, board, editError(err)
		}
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.ImageContent{MIMEType: "image/jpeg", Data: jpg}}}, board, nil
	})
	addTool(srv, "index_visual_scenes", "Detect coarse shots and replace indexed starts in this interval (60s max). Include observed emotion or reaction labels from get_storyboard.", nil, token, editHandler(func(ctx context.Context, in editing.Analysis) (editing.Shots, error) { return e.Index(ctx, token, in) }))
	addTool(srv, "search_visual_scenes", "Search your indexed shots by visual descriptor or client observation.", readOnly(), token, editHandler(func(ctx context.Context, in editing.ShotFilter) (editing.Shots, error) {
		return e.FindShots(ctx, token, in, false)
	}))
	addTool(srv, "find_reaction_shots", "Review indexed reaction tags, caption directions and shots without cues. Specify query to match an observation. Confirm visually before cutting.", readOnly(), token, editHandler(func(ctx context.Context, in editing.ShotFilter) (editing.Shots, error) {
		return e.FindShots(ctx, token, in, true)
	}))
}
