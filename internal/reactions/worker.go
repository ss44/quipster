package reactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"quipster/internal/store"
)

// Worker processes a single local queue. Storyboard returns an in-memory
// JPEG and is used only when a vision model is configured.
type Worker struct {
	Store      *store.Store
	Storyboard func(context.Context, int64, float64, float64) ([]byte, error)
	Models     Models
}

const rulesVersion = "v1"

func (w Worker) currentModels() (Models, error) {
	return (Settings{Store: w.Store, Defaults: w.Models}).Active()
}

func (m Models) profile(stage string) string {
	switch stage {
	case "rules":
		return rulesVersion
	case "text":
		if m.Text != "" {
			return fmt.Sprintf("%s:%q:%q", rulesVersion, m.URL, m.Text)
		}
	case "vision":
		if m.Vision != "" {
			return fmt.Sprintf("%s:%q:%q:%q", rulesVersion, m.URL, m.Text, m.Vision)
		}
	}
	return ""
}

// Schedule gradually backfills existing and newly indexed tracks. Leave
// queue depth bounded, even when a model is slower than library ingestion.
func (w Worker) Schedule(ctx context.Context) {
	var after int64
	for ctx.Err() == nil {
		next, err := w.enqueue(ctx, after)
		if err != nil && ctx.Err() == nil {
			log.Printf("[reactions] backfill: %v", err)
		}
		after = next
		delay := 3 * time.Second
		if after == 0 {
			delay = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (w Worker) enqueue(ctx context.Context, after int64) (int64, error) {
	busy, err := w.Store.ReactionQueueBusy(ctx)
	if err != nil || busy {
		return after, err
	}
	m, err := w.currentModels()
	if err != nil {
		return after, err
	}
	tasks, err := w.Store.PendingReactions(ctx, after, rulesVersion, m.profile("text"), m.profile("vision"))
	if err != nil || len(tasks) == 0 {
		return 0, err
	}
	return tasks[len(tasks)-1].MediaID, w.submit(tasks)
}

func (w Worker) submit(tasks []store.ReactionTask) error {
	specs := make([]store.JobSpec, 0, len(tasks))
	for _, task := range tasks {
		data, marshalErr := json.Marshal(task)
		if marshalErr != nil {
			return marshalErr
		}
		priority := -2
		if task.Stage == "text" {
			priority = -3
		}
		specs = append(specs, store.JobSpec{Type: "reactions", Payload: string(data), Priority: priority})
	}
	_, err := w.Store.EnqueueUniqueJobs(specs)
	return err
}

// Handle resumes a pass at the last committed window. A queued model stage
// becomes a no-op if the operator has since disabled that model.
func (w Worker) Handle(ctx context.Context, j *store.Job, progress func(float64)) error {
	var task store.ReactionTask
	if err := json.Unmarshal([]byte(j.Payload), &task); err != nil {
		return err
	}
	m, err := w.currentModels()
	if err != nil {
		return err
	}
	profile := m.profile(task.Stage)
	if profile == "" {
		return nil
	}
	p, err := w.Store.BeginReactionPass(ctx, task, profile)
	if err != nil || p == nil {
		return err
	}
	if err := w.runPass(ctx, task.Stage, p, m, progress); err != nil {
		return err
	}
	// A library-wide text pass may take days. Check this title's frames as
	// soon as its transcript is ready, ahead of the next text job.
	if task.Stage == "text" && p.Next > p.Last && m.Vision != "" {
		return w.submit([]store.ReactionTask{{Stage: "vision", MediaID: task.MediaID}})
	}
	return nil
}

func (w Worker) runPass(ctx context.Context, stage string, p *store.ReactionPass, m Models, progress func(float64)) error {
	for {
		// Recheck between requests so disabling a model stops a long pass
		// without waiting for the rest of the title or restarting a worker.
		if stage != "rules" {
			current, err := w.currentModels()
			if err != nil || current != m {
				return err
			}
		}
		hits, next, stepErr := w.step(ctx, stage, p, m)
		if errors.Is(stepErr, errModelsChanged) {
			return nil
		}
		if stepErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.Join(stepErr, w.Store.DelayReactions(ctx, p.ID))
		}
		saved, saveErr := w.Store.SaveReactions(ctx, p, next, hits)
		if saveErr != nil || !saved || next > p.Last {
			return saveErr
		}
		progress(float64(next) / float64(p.Last+1))
	}
}

func (w Worker) step(ctx context.Context, stage string, p *store.ReactionPass, m Models) ([]store.Reaction, int, error) {
	if stage == "vision" {
		return w.inspect(ctx, p, m)
	}
	// Two neighbors on either side give the model context across windows.
	// Only the central cues are eligible, so boundaries cannot create duplicates.
	size, pad := 128, 0
	if stage == "text" {
		size, pad = 24, 2
	}
	next := min(p.Last+1, p.Next+size)
	cues, err := w.Store.ReactionCues(ctx, p, max(0, p.Next-pad), next+pad)
	if err != nil || len(cues) == 0 {
		return nil, p.Last + 1, err
	}
	if stage == "text" {
		hits, modelErr := m.transcript(ctx, cues, p.Next, next-1)
		return hits, next, modelErr
	}
	var hits []store.Reaction
	for _, cue := range cues {
		hits = append(hits, classify(cue)...)
	}
	return hits, next, nil
}

var errModelsChanged = errors.New("reaction models changed")

func (w Worker) inspect(ctx context.Context, p *store.ReactionPass, m Models) ([]store.Reaction, int, error) {
	cue, err := w.Store.NextVisualCue(ctx, p)
	if err != nil || cue == nil {
		return nil, p.Last + 1, err
	}
	lo, hi := Bounds(cue.StartSec, cue.EndSec, p.Duration)
	if hi <= lo {
		return nil, cue.Idx + 1, nil
	}
	jpeg, err := w.Storyboard(ctx, p.MediaID, lo, hi)
	if err != nil {
		return nil, 0, err
	}
	// Decoding can wait behind a scan. Recheck before sharing the image.
	current, err := w.currentModels()
	if err != nil {
		return nil, 0, err
	}
	if current != m {
		return nil, 0, errModelsChanged
	}
	hits, err := m.visual(ctx, jpeg, cue.Idx)
	return hits, cue.Idx + 1, err
}
