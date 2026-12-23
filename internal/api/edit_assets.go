package api

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// logExceptAssets keeps short-lived download credentials out of request logs.
func logExceptAssets(next http.Handler) http.Handler {
	logged := middleware.Logger(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/edit-assets/") {
			next.ServeHTTP(w, r)
			return
		}
		logged.ServeHTTP(w, r)
	})
}

// handleEditAsset serves a cache hit with range support and never starts a render.
func (d Deps) handleEditAsset(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	q := r.URL.Query()
	id, idErr := strconv.ParseInt(q.Get("media"), 10, 64)
	expires, expiryErr := strconv.ParseInt(q.Get("expires"), 10, 64)
	if idErr != nil || expiryErr != nil {
		http.NotFound(w, r)
		return
	}
	f, mime, err := d.EditAssets.OpenDownload(key, id, expires, q.Get("sig"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close() //nolint:errcheck // read only
	name := "clip-" + key + filepath.Ext(f.Name())
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, name, time.Time{}, f)
}
