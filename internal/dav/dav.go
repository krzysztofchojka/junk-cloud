// Package dav udostępnia buckety przez WebDAV.
package dav

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/webdav"

	"junkcloud/internal/engine"
	"junkcloud/internal/files"
	"junkcloud/internal/guard"
	"junkcloud/internal/nodes"
)

type Server struct {
	E     *engine.Engine
	mu    sync.Mutex
	locks map[string]webdav.LockSystem
}

// fsys dopasowuje typ wyniku OpenFile.
type fsys struct{ *files.FS }

func (f fsys) OpenFile(ctx context.Context, n string, flag int, m os.FileMode) (webdav.File, error) {
	x, err := f.FS.OpenFile(ctx, n, flag, m)
	if err != nil {
		return nil, err
	}
	return x, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/-/ping" {
		nodes.Ping(s.E.S, "webdav", w)
		return
	}
	id, pass, _ := r.BasicAuth()
	f, err := files.Login(s.E, "webdav", guard.ClientIP(r), id, pass)
	var wait guard.Wait
	if errors.As(err, &wait) {
		w.Header().Set("Retry-After", strconv.Itoa(wait.Seconds()))
		http.Error(w, err.Error(), 429)
		return
	}
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="junk-cloud", charset="UTF-8"`)
		http.Error(w, "Podaj login i hasło z panelu: Dostęp → Nowy dostęp → WebDAV", 401)
		return
	}
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]webdav.LockSystem{}
	}
	l := s.locks[id]
	if l == nil {
		l = webdav.NewMemLS()
		s.locks[id] = l
	}
	s.mu.Unlock()
	if r.Method == http.MethodPut {
		r = r.WithContext(files.WithSize(r.Context(), r.ContentLength))
	}
	pre := ""
	if strings.HasPrefix(r.URL.Path, nodes.DAVPath+"/") || r.URL.Path == nodes.DAVPath {
		pre = nodes.DAVPath
	}
	(&webdav.Handler{Prefix: pre, FileSystem: fsys{f}, LockSystem: l}).ServeHTTP(w, r)
}
