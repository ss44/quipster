package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEditHistoryAndShots(t *testing.T) {
	s, err := Open(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	key, err := s.EditSigningKey()
	require.NoError(t, err)
	again, err := s.EditSigningKey()
	require.NoError(t, err)
	require.NotEmpty(t, key)
	require.Equal(t, key, again)
	for i := range 102 {
		require.NoError(t, s.SaveEdit("a", "batch", fmt.Sprint(i), "{}"))
	}
	_, err = s.LoadEdit("a", "batch", "0")
	require.Error(t, err)
	names, err := s.EditNames("a", "batch", 50)
	require.NoError(t, err)
	require.Len(t, names, 50)
	require.NoError(t, s.SaveEdit("a", "collection", "rough", "first"))
	require.NoError(t, s.SaveEdit("a", "collection", "rough", "second"))
	data, err := s.LoadEdit("a", "collection", "rough")
	require.NoError(t, err)
	require.Equal(t, "second", data)
	_, err = s.LoadEdit("b", "collection", "rough")
	require.Error(t, err)
	id, _, err := s.UpsertMedia("clip.mp4", "mp4", 30, 1, "clip", 0, 0, 0, "")
	require.NoError(t, err)
	shots := []Shot{{MediaID: id, Tags: "reaction", EndMs: 1000}}
	require.NoError(t, s.IndexShots(t.Context(), "a", id, 1, 0, 1000, shots))
	require.Error(t, s.IndexShots(t.Context(), "a", id, 1, 0, 1000, append(shots, shots...)))
	results, err := s.SearchShots(t.Context(), "a", id, "React", 3, false)
	require.NoError(t, err)
	require.Equal(t, shots, results)
	jobID, err := s.EnqueueJob("probe", "{}", 0)
	require.NoError(t, err)
	job, err := s.ClipJob(jobID)
	require.NoError(t, err)
	require.Nil(t, job)
}
