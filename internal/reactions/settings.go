package reactions

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"quipster/internal/store"
)

const settingsKey = "reaction_models"

// Settings shares one persisted configuration across API and worker processes.
// Environment defaults apply only until the first admin save.
type Settings struct {
	Store    *store.Store
	Defaults Models
}

// ModelConfig is the operator-editable, non-secret part of model settings.
type ModelConfig struct {
	URL     string `json:"url"`
	Text    string `json:"textModel"`
	Vision  string `json:"visionModel"`
	Enabled bool   `json:"enabled"`
}

// ModelView is safe to return to the admin UI. Credentials are write-only.
type ModelView struct {
	ModelConfig
	HasKey          bool `json:"hasKey"`
	FromEnvironment bool `json:"fromEnvironment"`
}

// ModelUpdate represents a complete configuration. Omit APIKey to keep it
// for the same endpoint, or pass an empty string to remove it.
type ModelUpdate struct {
	APIKey *string `json:"apiKey,omitempty"`
	ModelConfig
}

// ErrInvalidSettings identifies an operator-correctable configuration error.
var ErrInvalidSettings = errors.New("invalid model settings")

// A nil key in storage references the original environment key. Saving a
// model name alone should never copy an environment secret into SQLite.
func (s Settings) read() (ModelUpdate, bool, error) {
	raw, ok, err := s.Store.GetSetting(settingsKey)
	if err != nil {
		return ModelUpdate{}, false, err
	}
	if !ok {
		d := s.Defaults
		return ModelUpdate{ModelConfig: ModelConfig{URL: d.URL, Text: d.Text, Vision: d.Vision, Enabled: d.Text != "" || d.Vision != ""}}, false, nil
	}
	var record ModelUpdate
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return ModelUpdate{}, false, errors.New("cannot read saved reaction models")
	}
	return record, true, nil
}

func (s Settings) resolve(record ModelUpdate) Models {
	m := Models{URL: record.URL, Text: record.Text, Vision: record.Vision}
	if record.APIKey != nil {
		m.Key = *record.APIKey
	} else if record.URL != "" && record.URL == s.Defaults.URL {
		m.Key = s.Defaults.Key
	}
	return m
}

// View reports configured model names even while analysis is disabled.
func (s Settings) View() (ModelView, error) {
	record, saved, err := s.read()
	if err != nil {
		return ModelView{}, err
	}
	return ModelView{ModelConfig: record.ModelConfig, HasKey: s.resolve(record).Key != "", FromEnvironment: !saved && record.URL != ""}, nil
}

// Active reads a fresh snapshot before model work. A disabled override
// deliberately masks any configured environment defaults.
func (s Settings) Active() (Models, error) {
	record, _, err := s.read()
	if err != nil || !record.Enabled {
		return Models{}, err
	}
	m := s.resolve(record)
	return m, m.Validate()
}

// Save replaces the entire configuration in one SQLite write. Credentials
// must never follow edits to the URL, even when only the path changes.
func (s Settings) Save(in ModelUpdate) (ModelView, error) {
	old, _, err := s.read()
	if err != nil {
		return ModelView{}, err
	}
	in.URL = strings.TrimSpace(in.URL)
	in.Text = strings.TrimSpace(in.Text)
	in.Vision = strings.TrimSpace(in.Vision)
	switch {
	case in.APIKey != nil:
		key := strings.TrimSpace(*in.APIKey)
		in.APIKey = &key
	case in.URL == old.URL:
		in.APIKey = old.APIKey
	default:
		in.APIKey = new(string)
	}
	m := s.resolve(in)
	if in.Enabled && in.Text == "" && in.Vision == "" {
		return ModelView{}, fmt.Errorf("%w: enter a transcript or vision model to enable analysis", ErrInvalidSettings)
	}
	if err = m.Validate(); err != nil {
		return ModelView{}, fmt.Errorf("%w: %w", ErrInvalidSettings, err)
	}
	//nolint:gosec // Private SQLite record only. REST responses use ModelView, which has no key field.
	raw, err := json.Marshal(in)
	if err != nil {
		return ModelView{}, err
	}
	if err = s.Store.SetSetting(settingsKey, string(raw)); err != nil {
		return ModelView{}, err
	}
	return ModelView{ModelConfig: in.ModelConfig, HasKey: m.Key != ""}, nil
}
