package panel

import (
	"bytes"
	"net/http"
	"path"
	"strings"
	"time"
)

// ServeAsset podaje plik strony kreatora, zanim powstanie panel.
func ServeAsset(w http.ResponseWriter, r *http.Request, name string) {
	files, _ := pages(nil)
	b, ok := files[name]
	if !ok || path.Ext(name) == ".html" && !strings.HasPrefix(name, "setup") && name != "guest.html" {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", csp(""))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
}
