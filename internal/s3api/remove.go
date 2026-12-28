package s3api

import (
	"encoding/json"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"junkcloud/internal/store"
)

// targets czyta listę do usunięcia: "a/b.txt" to plik, a "a/b/" cały folder.
// Pustej ścieżki nie ma, więc całego bucketu nie da się skasować jednym wpisem.
func targets(q *req) ([]string, error) {
	var in struct{ Paths []string }
	if err := json.NewDecoder(http.MaxBytesReader(q.w, q.r.Body, 8<<20)).Decode(&in); err != nil || len(in.Paths) == 0 {
		return nil, &apiErr{400, "InvalidArgument", "Zła lista plików"}
	}
	for _, p := range in.Paths {
		if x, err := inLink(p, strings.HasSuffix(p, "/")); err != nil || x != p {
			return nil, errPath
		}
	}
	return in.Paths, nil
}

// measure liczy pliki, które zniknęłyby po usunięciu podanych pozycji.
func (s *Server) measure(q *req) (any, error) {
	ps, err := targets(q)
	if err != nil {
		return nil, err
	}
	if q.bucket.AskPeers {
		s.E.Peers.Refresh(q.r.Context())
	}
	var files, bytes int64
	for _, p := range ps {
		var n, b int64
		end := p + "\x00" // sam plik
		if strings.HasSuffix(p, "/") {
			end = store.PrefixEnd(p)
		}
		if err := s.E.S.DB.QueryRowContext(q.r.Context(), `SELECT COUNT(*),COALESCE(SUM(size),0) FROM objects
			WHERE bucket=? AND key>=? AND key<? AND tomb=0 AND substr(key,-1)<>'/'`, q.bucket.Name, p, end).Scan(&n, &b); err != nil {
			return nil, err
		}
		files, bytes = files+n, bytes+b
	}
	return map[string]int64{"files": files, "bytes": bytes}, nil
}

// remove usuwa pozycje od numeru from przez najwyżej zipTurn. Oddaje numer
// pozycji, od której zacząć następne zapytanie: niedokończony folder zostaje
// na swoim miejscu, a już usunięte pliki po prostu z niego znikają.
func (s *Server) remove(q *req, who string) (any, error) {
	ps, err := targets(q)
	if err != nil {
		return nil, err
	}
	from, err := strconv.Atoi(q.q.Get("from"))
	if err != nil || from < 0 {
		return nil, &apiErr{400, "InvalidArgument", "from"}
	}
	if q.bucket.AskPeers {
		s.E.Peers.Refresh(q.r.Context())
	}
	if q.q.Get("again") == "" {
		what := path.Base(ps[0])
		if len(ps) > 1 {
			what += " i inne, razem pozycji: " + strconv.Itoa(len(ps))
		}
		s.E.S.Event("info", "bucket "+q.bucket.Name, "%s usuwa w panelu: %s", who, what)
	}
	end, deleted := time.Now().Add(zipTurn), 0
	drop := func(key string) error {
		if err := q.r.Context().Err(); err != nil {
			return err
		}
		if err := s.E.DeleteObject(q.bucket.Name, key); err != nil {
			return err
		}
		if !strings.HasSuffix(key, "/") {
			deleted++
		}
		return nil
	}
	reply := func(i int) any {
		return map[string]any{"next": i, "done": i >= len(ps), "files": deleted}
	}
	for i := from; i < len(ps); i++ {
		if i > from && time.Now().After(end) {
			return reply(i), nil
		}
		if !strings.HasSuffix(ps[i], "/") {
			if ok, err := s.exists(q.bucket.Name, ps[i]); err != nil {
				return nil, err
			} else if ok {
				if err := drop(ps[i]); err != nil {
					return nil, err
				}
			}
			continue
		}
		for {
			l, err := s.E.S.ListAfter(q.bucket.Name, ps[i], "", 200)
			if err != nil {
				return nil, err
			}
			if len(l) == 0 {
				break
			}
			for _, x := range l {
				if err := drop(x.Key); err != nil {
					return nil, err
				}
			}
			if time.Now().After(end) {
				return reply(i), nil
			}
		}
	}
	return reply(len(ps)), nil
}
