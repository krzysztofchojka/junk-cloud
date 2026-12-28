package s3api

import (
	"crypto/hmac"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/store"
)

// Pliki w panelu: te same operacje co w linkach, na całym buckecie. Zamiast
// ciasteczka jest przepustka w adresie, bo obrazki, filmy i pobieranie idą
// prosto na adres S3 dowolnego serwera.
const (
	BrowseAPI = "/-/v1/browse/"
	TicketFor = 6 * time.Hour
)

var (
	errTicket = &apiErr{401, "TicketExpired", "Dostęp do plików wygasł, odśwież stronę"}
	errStale  = &apiErr{409, "Changed", "Ten plik zmienił się w międzyczasie. Otwórz go jeszcze raz"}
)

// Ticket daje kontu dostęp do plików jednego bucketu. Czy konto może go dostać,
// sprawdza panel, a browser pilnuje, żeby nadal mogło. Zmiana hasła unieważnia.
func (s *Server) Ticket(u *store.User, bucket string) string {
	return s.ticket(u, bucket, time.Now().Add(TicketFor).Unix())
}

func (s *Server) ticket(u *store.User, bucket string, exp int64) string {
	k := crypt.PassKeyless(s.Key, "junk-cloud/browse")
	return strconv.FormatInt(exp, 36) + "." + hex.EncodeToString([]byte(u.Name)) + "." +
		hex.EncodeToString(mac(k, fmt.Sprintf("%q\n%q\n%d\n%x", u.Name, bucket, exp, u.Hash)))
}

func (s *Server) browser(bucket string, r *http.Request) (*store.Link, *engine.Bucket, error) {
	t := r.URL.Query().Get("t")
	f := strings.Split(t, ".")
	if len(f) != 3 {
		return nil, nil, errTicket
	}
	exp, err := strconv.ParseInt(f[0], 36, 64)
	name, err2 := hex.DecodeString(f[1])
	var u store.User
	if err != nil || err2 != nil || time.Now().Unix() >= exp || s.E.S.Get(store.KUser, string(name), &u) != nil ||
		!hmac.Equal([]byte(t), []byte(s.ticket(&u, bucket, exp))) || u.Disabled || u.Role == "viewer" {
		return nil, nil, errTicket
	}
	b, err := s.E.Bucket(bucket)
	if err != nil || u.Role == store.Friend && b.Owner != u.Name {
		return nil, nil, errNoBucket
	}
	return &store.Link{ID: "panel/" + u.Name, Title: bucket, Bucket: bucket, View: true, Upload: true}, b, nil
}

// browseOp: operacje, których nie mają goście linków.
func (s *Server) browseOp(q *req, op string) (any, error) {
	switch op {
	case "zipinfo":
		return s.zipInfo(q)
	case "unzip":
		return s.unzip(q)
	case "clash":
		return s.clash(q)
	case "measure":
		return s.measure(q)
	case "remove":
		return s.remove(q, strings.TrimPrefix(q.key.ID, "link/panel/"))
	}
	p, err := inLink(q.q.Get("path"), false) // delete: tylko ta wersja pliku, np. rozpakowane archiwum
	if err != nil {
		return nil, err
	}
	vid, _, err := s.E.Head(q.r.Context(), q.bucket, p)
	if err != nil {
		return nil, err
	}
	if vid != q.q.Get("v") {
		return nil, errStale
	}
	return map[string]bool{"ok": true}, s.E.DeleteObject(q.bucket.Name, p)
}

// clash mówi, które z podanych nazw są już zajęte.
func (s *Server) clash(q *req) (any, error) {
	var in struct{ Paths []string }
	if err := json.NewDecoder(http.MaxBytesReader(q.w, q.r.Body, 32<<20)).Decode(&in); err != nil {
		return nil, &apiErr{400, "InvalidArgument", "Zła lista plików"}
	}
	if q.bucket.AskPeers {
		s.E.Peers.Refresh(q.r.Context())
	}
	out := []string{}
	for i, p := range in.Paths {
		if i%256 == 0 && q.r.Context().Err() != nil {
			return nil, q.r.Context().Err()
		}
		if ok, err := s.exists(q.bucket.Name, p); err != nil {
			return nil, err
		} else if ok {
			out = append(out, p)
		}
	}
	return map[string]any{"clash": out}, nil
}

func (s *Server) exists(bucket, key string) (bool, error) {
	var n int
	err := s.E.S.DB.QueryRow(`SELECT 1 FROM objects WHERE bucket=? AND key=? AND tomb=0`, bucket, key).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// objectAt czyta obiekt spod dowolnego miejsca. ZIP czyta się prawie po kolei,
// więc strumień otwiera się na nowo dopiero przy prawdziwym skoku.
type objectAt struct {
	e    *engine.Engine
	b    *engine.Bucket
	v    *store.Version
	rd   *engine.Reader
	pos  int64
	left int64 // ile jeszcze wolno przeczytać; <0: bez limitu
}

const skipAhead = 1 << 20

func (o *objectAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= o.v.Size {
		return 0, io.EOF
	}
	short := int64(len(p)) > o.v.Size-off
	if short {
		p = p[:o.v.Size-off]
	}
	if o.left >= 0 {
		if o.left -= int64(len(p)); o.left < 0 {
			return 0, errZipBig
		}
	}
	if o.rd != nil && off > o.pos && off-o.pos <= skipAhead {
		n, err := io.CopyN(io.Discard, o.rd, off-o.pos)
		o.pos += n
		if err != nil {
			o.Close()
		}
	}
	if o.rd == nil || o.pos != off {
		o.Close()
		rd, err := o.e.Open(o.b, o.v, off, o.v.Size-off)
		if err != nil {
			return 0, err
		}
		o.rd, o.pos = rd, off
	}
	n, err := io.ReadFull(o.rd, p)
	o.pos += int64(n)
	if err != nil {
		o.Close()
	} else if short {
		err = io.EOF
	}
	return n, err
}

func (o *objectAt) Close() {
	if o.rd != nil {
		o.rd.Close()
		o.rd = nil
	}
}
