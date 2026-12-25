package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"quipster/internal/reactions"
)

func (d Deps) reactionSettings() reactions.Settings {
	return reactions.Settings{Store: d.St, Defaults: d.ReactionDefaults}
}

func (d Deps) handleReactionModelsGet(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	view, err := d.reactionSettings().View()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not load reaction models.")
		return
	}
	writeJSON(w, view)
}

func (d Deps) handleReactionModelsPut(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		URL     *string `json:"url"`
		Text    *string `json:"textModel"`
		Vision  *string `json:"visionModel"`
		Enabled *bool   `json:"enabled"`
		APIKey  *string `json:"apiKey"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF || body.URL == nil || body.Text == nil || body.Vision == nil || body.Enabled == nil {
		writeErr(w, http.StatusBadRequest, "Provide the endpoint, both model fields and the analysis setting.")
		return
	}
	view, err := d.reactionSettings().Save(reactions.ModelUpdate{
		ModelConfig: reactions.ModelConfig{URL: *body.URL, Text: *body.Text, Vision: *body.Vision, Enabled: *body.Enabled},
		APIKey:      body.APIKey,
	})
	if errors.Is(err, reactions.ErrInvalidSettings) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not save reaction models.")
		return
	}
	writeJSON(w, view)
}
