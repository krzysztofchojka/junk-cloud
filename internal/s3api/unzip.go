package s3api

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"
	"golang.org/x/text/encoding/charmap"

	"junkcloud/internal/engine"
)

const (
	zipFiles = 100_000
	zipDir   = 32 << 20 // spis treści archiwum; w pamięci zajmuje kilka razy więcej
	zipSmall = 1 << 20  // mniejsze pliki zapisują się po kilka naraz
)

var (
	errZipBig = &apiErr{413, "TooLarge", "To archiwum ma za dużo plików, żeby je tu rozpakować"}
	errZip    = &apiErr{422, "NotAZip", "To nie jest archiwum ZIP albo jest uszkodzone"}
)

// Zmienne tylko dla testów.
var (
	zipTurn = 10 * time.Second // tyle pracuje jedno zapytanie, potem panel pyta o dalszy ciąg
	zipBeat = 10 * time.Second // tak często coś wysyłamy, żeby proxy nie zerwało ciszy
)

// zipEntry to plik z archiwum po sprawdzeniu nazwy. Why: czemu go nie rozpakujemy.
type zipEntry struct {
	f    *zip.File
	Name string `json:"n"`
	Size int64  `json:"s"`
	Why  string `json:"w,omitempty"` // path | pass | method
}

// zipName: starsze programy na Windows zapisują nazwy w CP852 i z ukośnikiem \.
func zipName(f *zip.File) string {
	n := f.Name
	if !utf8.ValidString(n) {
		if d, err := charmap.CodePage852.NewDecoder().String(n); err == nil {
			n = d
		}
	}
	n = strings.ReplaceAll(n, `\`, "/")
	for strings.HasPrefix(n, "./") {
		n = n[2:]
	}
	return n
}

// zipOpen czyta spis treści. Kolejność plików jest stała, więc numer pliku
// wystarcza, żeby wznowić rozpakowywanie na dowolnym serwerze.
func (s *Server) zipOpen(q *req) (string, *objectAt, []zipEntry, error) {
	p, err := inLink(q.q.Get("path"), false)
	if err != nil {
		return "", nil, nil, err
	}
	vid, v, err := s.E.Head(q.r.Context(), q.bucket, p)
	if err != nil {
		return "", nil, nil, err
	}
	at := &objectAt{e: s.E, b: q.bucket, v: v, left: zipDir}
	z, err := zip.NewReader(at, v.Size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		at.Close()
		if errors.Is(err, errZipBig) {
			return "", nil, nil, errZipBig
		}
		if errors.Is(err, zip.ErrFormat) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return "", nil, nil, errZip
		}
		return "", nil, nil, err
	}
	at.left = -1
	l := []zipEntry{}
	for _, f := range z.File {
		n := zipName(f)
		if n == "" || strings.HasSuffix(n, "/") || f.Mode().IsDir() {
			continue
		}
		e := zipEntry{f: f, Name: n, Size: int64(f.UncompressedSize64)}
		if c, err := inLink(n, false); err != nil || e.Size < 0 || f.Mode()&fs.ModeType != 0 {
			e.Why = "path"
			e.Name = strings.ToValidUTF8(n, "?")
		} else if e.Name = c; f.Flags&1 != 0 {
			e.Why = "pass"
		} else if f.Method != zip.Store && f.Method != zip.Deflate {
			e.Why = "method"
		}
		if l = append(l, e); len(l) > zipFiles {
			at.Close()
			return "", nil, nil, errZipBig
		}
	}
	return vid, at, l, nil
}

func (s *Server) zipSlot() (func(), error) {
	select {
	case s.zips <- struct{}{}:
		return func() { <-s.zips }, nil
	default:
		return nil, &apiErr{503, "SlowDown", "Trwa już kilka operacji na archiwach, spróbuj za chwilę"}
	}
}

func (s *Server) zipInfo(q *req) (any, error) {
	free, err := s.zipSlot()
	if err != nil {
		return nil, err
	}
	defer free()
	vid, at, l, err := s.zipOpen(q)
	if err != nil {
		return nil, err
	}
	at.Close()
	return map[string]any{"v": vid, "items": l}, nil
}

// zipJunk: pliki, które dorzucają systemy, a nikt ich nie chce.
func zipJunk(n string) bool {
	b := n[strings.LastIndexByte(n, '/')+1:]
	return strings.HasPrefix(n, "__MACOSX/") || strings.EqualFold(b, ".ds_store") || strings.EqualFold(b, "thumbs.db") || strings.EqualFold(b, "desktop.ini")
}

// unzip rozpakowuje pliki od numeru from przez najwyżej zipTurn i oddaje numer
// następnego. Powtórzone zapytanie nie robi szkody: istniejące pliki są
// pomijane albo zastępowane tą samą treścią.
//
// to: folder docelowy, strip: folder główny archiwum do pominięcia,
// junk: pomiń śmieci systemowe, over: zastępuj istniejące.
func (s *Server) unzip(q *req) (any, error) {
	to, err := inLink(q.q.Get("to"), true)
	if err != nil {
		return nil, err
	}
	strip, junk, over := q.q.Get("strip"), q.q.Get("junk") != "", q.q.Get("over") != ""
	from, err := strconv.Atoi(q.q.Get("from"))
	if err != nil || from < 0 {
		return nil, &apiErr{400, "InvalidArgument", "from"}
	}
	free, err := s.zipSlot()
	if err != nil {
		return nil, err
	}
	defer free()
	vid, at, l, err := s.zipOpen(q)
	if err != nil {
		return nil, err
	}
	defer at.Close()
	if vid != q.q.Get("v") {
		return nil, errStale
	}
	from = min(from, len(l))
	if from == 0 {
		// Suma bez zastępowanych plików, więc ostrożna: lepiej odmówić przed
		// startem niż w połowie. Każdy plik i tak sprawdza limit osobno.
		var sum int64
		for _, e := range l {
			if e.Why == "" && !(junk && zipJunk(e.Name)) {
				if sum += e.Size; sum < 0 {
					return nil, errQuota
				}
			}
		}
		if !over {
			if err := Quota(s.E, q.bucket, "", sum); err != nil {
				return nil, err
			}
		}
	}

	beat := s.beat(q.w)
	var wrote, skipped atomic.Int64
	g, ctx := errgroup.WithContext(q.r.Context())
	g.SetLimit(12)
	end := time.Now().Add(zipTurn)
	i := from
	for ; i < len(l) && ctx.Err() == nil && (i == from || time.Now().Before(end)); i++ {
		e := l[i]
		if junk && zipJunk(e.Name) {
			continue
		}
		name := e.Name
		if strip != "" {
			name = strings.TrimPrefix(name, strip+"/")
		}
		key, err := inLink(to+name, false)
		if e.Why != "" || err != nil {
			skipped.Add(1)
			continue
		}
		if !over {
			if ok, err := s.exists(q.bucket.Name, key); err != nil {
				g.Go(func() error { return err })
				break
			} else if ok {
				skipped.Add(1)
				continue
			}
		}
		save := func(r io.Reader) error {
			ok, err := s.zipPut(ctx, q.bucket, key, e, r, over)
			if ok {
				wrote.Add(1)
			} else if err == nil {
				skipped.Add(1)
			}
			return err
		}
		rd, err := e.f.Open()
		if err == nil && e.Size <= zipSmall {
			// Archiwum czyta tylko ta pętla, równolegle idą same zapisy.
			var buf []byte
			if buf, err = io.ReadAll(io.LimitReader(rd, e.Size+1)); err == nil {
				g.Go(func() error { return save(bytes.NewReader(buf)) })
			}
		} else if err == nil {
			err = save(rd)
		}
		if rd != nil {
			rd.Close()
		}
		if err != nil {
			err = zipErr(err, e.Name)
			g.Go(func() error { return err })
			break
		}
	}
	err = g.Wait()
	if quiet := beat(); err != nil && !quiet {
		a := s.asErr(q.w, err) // nagłówek 200 już poszedł
		return map[string]string{"code": a.Code, "error": a.Msg}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := q.r.Context().Err(); err != nil {
		return nil, err
	}
	return map[string]any{"next": i, "done": i == len(l), "files": wrote.Load(), "skipped": skipped.Load()}, nil
}

func zipErr(err error, name string) error {
	var c flate.CorruptInputError
	if errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &c) {
		return &apiErr{422, "BadZip", "Uszkodzony plik w archiwum: " + name}
	}
	return err
}

// zipPut zapisuje jeden plik. false bez błędu: ktoś właśnie zajął tę nazwę.
func (s *Server) zipPut(ctx context.Context, b *engine.Bucket, key string, e zipEntry, r io.Reader, over bool) (bool, error) {
	if err := Quota(s.E, b, key, e.Size); err != nil {
		return false, err
	}
	check := func(w *engine.Written) error {
		if w.Size != e.Size { // rozmiar ze spisu treści bywa zmyślony
			return zip.ErrFormat
		}
		return nil
	}
	cond := func(t *sql.Tx) error {
		if over {
			return nil
		}
		var n int
		err := t.QueryRow(`SELECT 1 FROM objects WHERE bucket=? AND key=? AND tomb=0`, b.Name, key).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		return errTaken
	}
	_, _, err := s.E.PutObjectIf(engine.WithSize(ctx, e.Size), b, key, ctype(key), nil, io.LimitReader(r, e.Size+1), check, cond)
	if errors.Is(err, errTaken) {
		return false, nil
	}
	return err == nil, zipErr(err, e.Name)
}

// beat wysyła spacje, dopóki trwa praca: JSON je ignoruje, a proxy widzi ruch.
// Zwrócona funkcja kończy i mówi, czy nic jeszcze nie poszło.
func (s *Server) beat(w http.ResponseWriter) func() (quiet bool) {
	stop, sent := make(chan struct{}), false
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(zipBeat)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if !sent {
					w.Header().Set("Content-Type", "application/json")
				}
				sent = true
				io.WriteString(w, " ")
				http.NewResponseController(w).Flush()
			}
		}
	})
	return func() bool { close(stop); wg.Wait(); return !sent }
}
