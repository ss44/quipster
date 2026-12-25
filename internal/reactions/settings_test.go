package reactions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModelSettingsKeys(t *testing.T) {
	st, _ := library(t, "[applause]")
	s := Settings{Store: st, Defaults: Models{URL: "https://host/chat", Key: "env-value", Text: "text"}}
	m, err := s.Active()
	require.NoError(t, err)
	require.Equal(t, s.Defaults, m)
	update := ModelUpdate{ModelConfig: ModelConfig{URL: m.URL, Text: "new-text", Enabled: true}}
	view, err := s.Save(update)
	require.NoError(t, err)
	require.True(t, view.HasKey)
	raw, _, err := st.GetSetting(settingsKey)
	require.NoError(t, err)
	require.NotContains(t, raw, "env-value")
	m, err = s.Active()
	require.NoError(t, err)
	require.Equal(t, "env-value", m.Key)
	key := "ui-value"
	update.APIKey = &key
	_, err = s.Save(update)
	require.NoError(t, err)
	update.APIKey = nil
	update.Vision = "vision"
	_, err = s.Save(update)
	require.NoError(t, err)
	m, err = (Settings{Store: st}).Active()
	require.NoError(t, err)
	require.Equal(t, "ui-value", m.Key)
	update.URL += "/other"
	view, err = s.Save(update)
	require.NoError(t, err)
	require.False(t, view.HasKey)
	other, err := s.Active()
	require.NoError(t, err)
	require.Empty(t, other.Key)
	require.NotEqual(t, m.profile("text"), other.profile("text"))
	update.URL = m.URL
	update.APIKey = new(string)
	view, err = s.Save(update)
	require.NoError(t, err)
	require.False(t, view.HasKey)
	update.Enabled = false
	_, err = s.Save(update)
	require.NoError(t, err)
	m, err = s.Active()
	require.NoError(t, err)
	require.Zero(t, m)
	require.NoError(t, st.SetSetting(settingsKey, "bad json"))
	_, err = s.Active()
	require.Error(t, err)
}

func TestLiveModelChange(t *testing.T) {
	st, _ := library(t, make([]string, 50)...)
	w := Worker{Store: st}
	runStage(t, w, "rules")
	s := Settings{Store: st}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer live-key" {
			t.Error("missing key")
		}
		if _, err := s.Save(ModelUpdate{}); err != nil {
			t.Error(err)
		}
		if _, err := rw.Write([]byte(`{"choices":[{"message":{"content":"{\"reactions\":[]}"}}]}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	key := "live-key"
	in := ModelUpdate{ModelConfig: ModelConfig{URL: server.URL, Text: "test", Enabled: true}, APIKey: &key}
	_, err := s.Save(in)
	require.NoError(t, err)
	runStage(t, w, "text")
	require.EqualValues(t, 1, calls.Load())
	last, err := w.enqueue(t.Context(), 0)
	require.NoError(t, err)
	require.Zero(t, last)
}

func TestDisableVisionDuringDecode(t *testing.T) {
	st, _ := library(t, "[applause]")
	s := Settings{Store: st}
	w := Worker{Store: st, Storyboard: func(context.Context, int64, float64, float64) ([]byte, error) {
		_, err := s.Save(ModelUpdate{})
		require.NoError(t, err)
		return []byte("jpeg"), nil
	}}
	runStage(t, w, "rules")
	_, err := s.Save(ModelUpdate{ModelConfig: ModelConfig{URL: "http://127.0.0.1:1", Vision: "test", Enabled: true}})
	require.NoError(t, err)
	runStage(t, w, "vision")
}
