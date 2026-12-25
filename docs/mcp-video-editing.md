# Preparing a sequence for an editing MCP

Quipster finds and prepares footage. An AI client can pass local files or an
OpenTimelineIO timeline to an editor that accepts those inputs. The editor
controls the project, transitions and final mix. The `prepare_video_edit` prompt
walks a client through this workflow.

## Connect the services

Set these variables on the Quipster API process and supply a fresh token
through your MCP client's bearer-token configuration.

```sh
MCP_ENABLED=1
MCP_TOKENS=replace-with-a-long-random-token:clip
MCP_PUBLIC_URL=https://quipster.example.com
```

Connect to `https://quipster.example.com/mcp`. Use an origin the downloader
can reach. Without a valid HTTP(S) base, resolve returned relative links
against the API origin. Keep a clip worker running. Upgrade remote workers
with the coordinator before sending new profiles, since older renderers can
interpret an unknown preset as an accurate cut. ProRes files can exceed the
remote worker upload limit of 1 GiB. Prefer shorter selections for that profile.

Start with `get_capabilities({})`. The `read` grant covers discovery, cue timing
and captions. The `clip` grant adds visual and audio inspection, collections,
rendering, downloads and timelines. No admin access is needed.

## Find and verify a cut

1. Call `find_clips` with a query such as the following.

   ```json
   {
     "query": "everything is under control",
     "mode": "hybrid",
     "minDurationSec": 1,
     "maxDurationSec": 6,
     "minHeight": 720,
     "maxPerTitle": 1,
     "includeContext": true,
     "limit": 5
   }
   ```

   The service applies filters to one ranked page of up to 50 candidates
   and returns up to 20. Follow `nextPage` even when a page is empty. Diversity
   caps apply per page. Use `excludeMediaIds` and `excludeChunkIds` for previous
   choices. Other filters include `show`, `title`, `kind` (movie or episode),
   `season`, `episode`, `minWidth`, `minScore`, `maxWordsPerSec` and `minCueGapSec`.
   `exactPhrase` checks a case-insensitive substring within each keyword hit.
   `find_similar_clips` accepts a seed `chunkId` instead of a query. It uses
   the seed's text and excludes that hit. Check the returned mode because
   semantic and hybrid searches fall back to keyword without an embedder.

2. Call `get_transcript` with a `chunkId` or with `mediaId`, `startSec` and
   `endSec`. These alternatives are mutually exclusive. Cue times are in
   source seconds. `suggest_cut_points` takes a `chunkId` and extends the line
   by up to half a second within adjacent cue gaps. Add `"analyzeAudio":true`
   to check up to one second on each side for at least 80 ms of low audio.
   `quietIn` and `quietOut` identify measured cuts. Other boundaries use
   subtitle timing, which can include music or speech.

3. Inspect `get_storyboard` using the same selection, optionally with
   `frameCount` from 1 to 12. The JPEG tiles and `timesSec` are in row-major
   order. The default is six samples over a maximum of 60 seconds.
   For library-wide candidates, call `search_quotes` with `mode: "reactions"` and
   a query like `"bewildered"`. Inspect `reaction.source` and preview the returned
   `mediaId`, `startSec` and `endSec` to include the lead-in before the response.
   The parent `chunkId` can cover a different interval.

   To save your own observations, inspect the footage and supply them to
   `index_visual_scenes`, for example

   ```json
   {
     "mediaId": 142,
     "startSec": 310,
     "endSec": 320,
     "labels": [{"timeSec": 315.5, "tags": "surprised reaction, raised eyebrows"}]
   }
   ```

   Indexing runs on demand at roughly four samples per second. It uses
   between-frame RGB changes to estimate cuts and records lighting, color
   and cue absence. Fast motion can produce extra cuts. Short shots can be
   missed. Bracketed subtitle directions such as `[laughs]` are marked as caption evidence. Visual emotion and action labels come from the client. Reindexing replaces
   shots starting in that window, including their previous labels.
   `search_visual_scenes` matches a descriptor or label substring.
   `find_reaction_shots` defaults to explicit reaction tags, caption reactions and shots without cues. Supply a `query` to
   search for an observed reaction instead. Confirm candidates visually.

## Prepare an edit

Pass the following shape to `export_timeline` for a draft without rendering.
Pass it to `prepare_edit_assets` when ready. Replace the example IDs with
search results. `clip_from_quote` accepts one `chunkId` with optional handles,
preset and `includeSubtitles` and returns the same batch shape.

```json
{
  "clips": [
    {"chunkId": "142_87-89", "label": "Setup", "preRollMs": 300, "postRollMs": 500},
    {"mediaId": 142, "startSec": 315.2, "endSec": 317.8, "label": "Reaction"}
  ],
  "preset": "editor_source",
  "includeSubtitles": true
}
```

Each batch accepts 1–20 ordered selections. Handles are independently bounded
to 0–5000 ms and clamped to known source boundaries. The clip duration limit
includes both handles. To reuse the list, call `save_clip_collection` with
`name` and `clips`. Saving the same name replaces it. Use `list_clip_collections`
and `get_clip_collection` to retrieve it. Pass `collection` instead of `clips`
to prepare or draft. Quote IDs are resolved again each time. Use explicit
times to preserve a particular interval across subtitle changes.

| Preset | Output |
| --- | --- |
| `editor_1080p` (default) | 1920×1080 H.264 MP4 with letterboxing |
| `editor_source` | H.264 MP4 at source cadence and dimensions, padded to even pixels |
| `vertical_social`, `square_social` | Center crop to 1080×1920 or 1080×1080 H.264 MP4 |
| `prores` | ProRes 422 MOV with PCM audio when present |
| `audio_only` | 48 kHz PCM WAV from the selected track |
| `preview`, `accurate`, `gif` | Existing server profiles and duration limits |

Poll `get_clip_status` with `{"batchId":"…"}` after the indicated
`retryAfterMs`. It also accepts a `jobId` from `create_clip`. A batch can
contain both successful and failed items. Check each asset in order.
`CLIP_TOO_LONG` calls for shorter selections. For `ASSET_EXPIRED`, prepare
the selection again. For `RENDER_BUSY`, wait for the recommended retry time.
The server retains the latest 100 batch manifests per token. Collections
and visual records also belong to that token. Rotating it changes the namespace.

## Hand off the files

**HTTP downloads.** Fetch each ready `downloadUrl` and save it as `filename`.
The signed link grants access to that single cached file for up to 15 minutes.
Keep links out of logs, including reverse proxy query logs. Poll again to renew
a link. Cache eviction or archiving can make it unavailable sooner. The signing
key is stored in the Quipster database. Existing public REST routes retain
their original access policy. Protect the deployment accordingly.

Call `export_timeline` with the ready `batchId` and save the returned `otio`
string as `edit.otio` next to the files. Relative references keep links portable.
Draft timings use requested durations. The ready timeline uses measured
durations when FFprobe succeeds. For editors without OTIO support, import the
manifest's files in order and use the returned durations and labels.

**Captions.** Save each returned `srt` next to its clip. These are editable
sidecars. Use `export_subtitles` with the final source interval and `format`
of `srt`, `vtt` or `json` for separate export. Cue times are clipped and
rebased to zero. Transcript requests are limited to 300 seconds, 200 cues and
32 KiB of cue text. A large sidecar can return `captionError` in the manifest.
Request it separately or split the interval.

**Shared folder.** Configure an existing writable `MCP_EXPORT_DIR` and grant
`clip+export` explicitly. Admin alone does not grant filesystem export. In
Docker, mount the desired host folder at that container path. Call
`export_workspace` with a ready `batchId` and resolve `directory` under the
editor's own mount. The new folder holds the timeline, unique assets and any
requested inline SRTs. Existing directories are never overwritten. Exports
are outside cache cleanup, so manage their disk usage separately.

**Stdio.** This transport replaces the HTTP listener. Use `MCP_STDIO_EXPORT=1`
with the shared directory for local handoff, or point `MCP_PUBLIC_URL` at an
MCP-enabled API process sharing the database and cache. The stdio process
still requires a nonempty `MCP_TOKENS` setting to enable MCP.
