package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"quipster/internal/reactions"
)

func TestReactionModelAdmin(t *testing.T) {
	st, d := newEnv(t)
	d.APIToken = "admin"
	d.ReactionDefaults = reactions.Models{URL: "https://provider.test/chat", Text: "original", Key: "env-value"}
	h := Router(d)
	const path = "/api/admin/reaction-models"
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		require.Equal(t, http.StatusUnauthorized, do(t, h, method, path, nil, nil).Code)
	}
	headers := map[string]string{"X-API-Token": "admin"}
	get := func() map[string]any {
		rr := do(t, h, http.MethodGet, path, nil, headers)
		require.Equal(t, http.StatusOK, rr.Code)
		require.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
		require.NotContains(t, rr.Body.String(), "env-value")
		require.NotContains(t, rr.Body.String(), "new-value")
		return decodeMap(t, rr)
	}
	require.Equal(t, true, get()["fromEnvironment"])
	require.Equal(t, true, get()["hasKey"])
	require.Equal(t, "original", get()["textModel"])
	require.NoError(t, st.SetLibraryPaths([]string{"shows"}))
	data := `{"url":"https://provider.test/chat","textModel":" new ","visionModel":"frames","enabled":false,"apiKey":"new-value"}`
	rr := do(t, h, http.MethodPut, path, strings.NewReader(data), headers)
	require.Equal(t, http.StatusOK, rr.Code)
	require.NotContains(t, rr.Body.String(), "new-value")
	require.Equal(t, false, get()["enabled"])
	require.Equal(t, "new", get()["textModel"])
	require.Equal(t, "frames", get()["visionModel"])
	require.Equal(t, true, get()["hasKey"])
	require.Equal(t, false, get()["fromEnvironment"])
	folders, err := st.GetLibraryPaths()
	require.NoError(t, err)
	require.Equal(t, []string{"shows"}, folders)
	for _, invalid := range []string{"null", "{}", data + "{}", strings.Replace(data, "https", "file", 1),
		strings.Replace(data, "provider.test", "foo:secret@host", 1), strings.Replace(data, "/chat", "/chat?token=secret", 1),
		`{"url":"https://provider.test","textModel":"","visionModel":"","enabled":true}`, strings.Repeat("x", 17000)} {
		rr = do(t, h, http.MethodPut, path, strings.NewReader(invalid), headers)
		require.Equal(t, http.StatusBadRequest, rr.Code)
		require.NotContains(t, rr.Body.String(), "secret")
	}
	require.Equal(t, "new", get()["textModel"])
}
