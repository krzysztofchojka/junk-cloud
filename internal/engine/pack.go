package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

// Pakowanie: małe kawałki jadą do providera w jednej paczce, a wpis o kopii
// pamięta przesunięcie. Paczka jest usuwana, gdy zniknie ostatni jej kawałek,
// i przepisywana, gdy żywa zostaje mniej niż połowa.
const (
	packSmall  = 4 << 20
	packTarget = 16 << 20
	packItems  = 2000
)

// Czas zbierania paczki: krótki, gdy klient czeka na tę kopię, długi, gdy ma
// już potwierdzenie z innego dysku. Zmienne, bo testy je skracają.
var (
	packUrgent = 1500 * time.Millisecond
	packLinger = 45 * time.Second
)

// blobOf to wyrażenie zgodne z indeksem place_blob.
const blobOf = `json_extract(CAST(doc AS TEXT),'$.blob')`

type packItem struct {
	chunk string
	size  int64
	done  chan error
}

type pack struct {
	items []*packItem
	size  int64
	due   time.Time
	timer *time.Timer
}

type packer struct {
	mu   sync.Mutex
	open map[string]*pack
}

func (p *prov) packs(size int64) bool {
	on := p.P.Pack == "on" || (p.P.Pack == "" && p.P.Type == "filejump")
	return on && size > 0 && size <= packSmall
}

// packPut dokłada kawałek do zbieranej paczki i czeka na jej wysłanie.
func (e *Engine) packPut(p *prov, bucket, chunk string, size int64, urgent bool) error {
	it := &packItem{chunk, size, make(chan error, 1)}
	k := p.ID + "/" + bucket
	wait := packLinger
	if urgent {
		wait = packUrgent
	}
	e.pk.mu.Lock()
	b := e.pk.open[k]
	if b == nil {
		b = &pack{due: time.Now().Add(wait)}
		b.timer = time.AfterFunc(wait, func() { e.closePack(k, b, p) })
		e.pk.open[k] = b
	} else if d := time.Now().Add(wait); d.Before(b.due) {
		b.due = d
		b.timer.Reset(wait)
	}
	b.items = append(b.items, it)
	b.size += size
	full := b.size >= packTarget || len(b.items) >= packItems
	e.pk.mu.Unlock()
	if full {
		go e.closePack(k, b, p)
	}
	select {
	case err := <-it.done:
		return err
	case <-e.ctx.Done():
		return e.ctx.Err()
	}
}

func (e *Engine) closePack(k string, b *pack, p *prov) {
	e.pk.mu.Lock()
	if e.pk.open[k] != b { // ktoś już zamknął
		e.pk.mu.Unlock()
		return
	}
	delete(e.pk.open, k)
	b.timer.Stop()
	e.pk.mu.Unlock()
	e.sendPack(p, b.items)
}

// sendPack wysyła paczkę i zapisuje kopie wszystkich jej kawałków.
func (e *Engine) sendPack(p *prov, items []*packItem) {
	if e.ctx.Err() != nil {
		return
	}
	ctx := e.ctx
	// Najpierw upewnij się, że każdy kawałek da się odczytać w całości;
	// jeden zepsuty nie może zatrzymać reszty.
	bad := make([]error, len(items))
	var g errgroup.Group
	g.SetLimit(8)
	for i, it := range items {
		g.Go(func() error {
			r, err := e.sealedReader(ctx, it.chunk, it.size)
			if err == nil {
				r.Close()
			}
			bad[i] = err
			return nil
		})
	}
	g.Wait()
	var ok []*packItem
	var size int64
	for i, it := range items {
		if bad[i] != nil {
			it.done <- bad[i]
			continue
		}
		ok = append(ok, it)
		size += it.size
	}
	if len(ok) == 0 {
		return
	}
	blob := blobName(crypt.ID())
	if len(ok) == 1 {
		blob = blobName(ok[0].chunk)
	}
	err := e.S.Tx(func(t *sql.Tx) error { // ślad na wypadek awarii w trakcie
		_, err := t.Exec(`INSERT OR IGNORE INTO packing VALUES(?,?)`, p.ID, blob)
		return err
	})
	var rid string
	if err == nil {
		rid, err = p.Put(ctx, blob, size, func() (io.ReadCloser, error) { return e.packBody(ctx, ok), nil })
	}
	if err == nil {
		e.mu.Lock()
		p.used += size
		e.mu.Unlock()
		var off int64
		res := make([]error, len(ok))
		var wg sync.WaitGroup
		for i, it := range ok {
			pl := store.Place{Blob: blob, Off: off, Len: it.size, RID: rid}
			if len(ok) > 1 {
				pl.Pack = size
			}
			off += it.size
			wg.Add(1)
			go func() {
				defer wg.Done()
				if res[i] = e.putPlace(store.PlaceKey(it.chunk, p.ID), pl); res[i] == nil {
					e.Cache.copied(it.chunk)
				}
			}()
		}
		wg.Wait()
		err = errors.Join(res...)
	}
	e.S.Tx(func(t *sql.Tx) error {
		if err != nil && len(ok) > 1 { // mogła dotrzeć mimo błędu
			if e2 := queueDelete(t, p.ID, store.Place{Blob: blob, RID: rid}); e2 != nil {
				return e2
			}
		}
		_, e2 := t.Exec(`DELETE FROM packing WHERE provider=? AND blob=?`, p.ID, blob)
		return e2
	})
	for _, it := range ok {
		it.done <- err
	}
}

// packBody czyta kawałki jeden po drugim, bez trzymania wszystkich otwartych.
func (e *Engine) packBody(ctx context.Context, items []*packItem) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		for _, it := range items {
			r, err := e.sealedReader(ctx, it.chunk, it.size)
			if err != nil {
				pw.CloseWithError(fmt.Errorf("%w: %w", errSource, err))
				return
			}
			_, err = io.Copy(pw, r)
			r.Close()
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.Close()
	}()
	return pr
}

var errSource = errors.New("kawałek paczki nieczytelny")

// recoverPacks po awarii oddaje do skasowania paczki bez zapisanych kopii.
func (e *Engine) recoverPacks() error {
	return e.S.Tx(func(t *sql.Tx) error {
		if _, err := t.Exec(`INSERT OR IGNORE INTO delq SELECT provider,blob,'' FROM packing`); err != nil {
			return err
		}
		_, err := t.Exec(`DELETE FROM packing`)
		return err
	})
}

// blobUsed mówi, czy jakikolwiek kawałek nadal leży w tym pliku.
func (e *Engine) blobUsed(prov, blob string) (bool, error) {
	var n int
	err := e.S.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM places WHERE provider=? AND `+blobOf+`=?)`, prov, blob).Scan(&n)
	return n > 0, err
}

// repack przepisuje paczki, w których ponad połowa to już śmieci.
func (e *Engine) repack() error {
	for _, p := range e.allProvs() {
		if p.P.State != "" || !p.Online() {
			continue
		}
		rows, err := e.S.DB.Query(`SELECT `+blobOf+` b FROM places WHERE provider=? GROUP BY b
			HAVING MAX(json_extract(CAST(doc AS TEXT),'$.pack'))>2*SUM(size) LIMIT 20`, p.ID)
		if err != nil {
			return err
		}
		var blobs []string
		for rows.Next() {
			var b string
			rows.Scan(&b)
			blobs = append(blobs, b)
		}
		rows.Close()
		var items []*packItem
		var size int64
		var old []string
		for i, b := range blobs {
			rows, err := e.S.DB.Query(`SELECT chunk,size,EXISTS(SELECT 1 FROM chunks c WHERE c.chunk=places.chunk) FROM places WHERE provider=? AND `+blobOf+`=?`, p.ID, b)
			if err != nil {
				return err
			}
			var in []*packItem
			var sum int64
			all := true
			for rows.Next() {
				it, known := &packItem{done: make(chan error, 1)}, false
				rows.Scan(&it.chunk, &it.size, &known)
				in = append(in, it)
				sum += it.size
				all = all && known
			}
			rows.Close()
			// Kawałek bez pliku może należeć do wysyłki trwającej na innym node.
			// Przepisany stałby się nasz i sprzątanie uznałoby go za porzucony.
			if all {
				items, size, old = append(items, in...), size+sum, append(old, b)
			}
			if len(items) == 0 {
				continue
			}
			if size >= packTarget || i == len(blobs)-1 {
				e.sendPack(p, items)
				if err := e.S.Tx(func(t *sql.Tx) error {
					for _, b := range old { // kolejka skasuje tylko nieużywane
						if err := queueDelete(t, p.ID, store.Place{Blob: b}); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					return err
				}
				items, size, old = nil, 0, nil
			}
		}
	}
	return nil
}

func isPack(chunk string, p store.Place) bool { return path.Base(p.Blob) != chunk }
