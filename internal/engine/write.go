package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"slices"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// upload to wysyłka jednego kawałka na jedną pozycję mirrora.
type upload struct {
	done chan struct{}
	err  error
}

// Written to zapisane dane, jeszcze niewidoczne jako obiekt.
type Written struct {
	Size   int64
	MD5    []byte
	Chunks []store.Chunk
	acks   []func(context.Context) error
}

func (e *Engine) NewDEK(b *Bucket) (dek, wrapped []byte) {
	if !b.Encrypt {
		return nil, nil
	}
	dek = crypt.Random(32)
	return dek, crypt.SealBox(b.key, dek, "dek")
}

func (b *Bucket) OpenDEK(wrapped []byte) ([]byte, error) {
	if len(wrapped) == 0 {
		return nil, nil
	}
	return crypt.OpenBox(b.key, wrapped, "dek")
}

// Write dzieli strumień na kawałki, zapisuje je trwale w cache i od razu
// zaczyna wysyłać kopie. Dane z tym samym file trafiają w puli na jeden dysk.
// Po zapisaniu wyniku w bazie trzeba wywołać Release (albo Discard).
func (e *Engine) Write(ctx context.Context, b *Bucket, file string, dek []byte, r io.Reader) (*Written, error) {
	w := &Written{}
	e.reserveHome(ctx, b, file)
	sum := md5.New()
	br := bufio.NewReaderSize(r, crypt.Frame)
	for {
		if _, err := br.Peek(1); err == io.EOF {
			break
		} else if err != nil {
			e.Discard(w.Chunks)
			return nil, err
		}
		c, err := e.writeChunk(ctx, b, dek, br, sum)
		if err != nil {
			e.Discard(w.Chunks)
			return nil, err
		}
		e.hold(c.ID)
		w.Size += c.Size
		w.Chunks = append(w.Chunks, c)
		if err := e.draft(b, c); err != nil {
			e.Discard(w.Chunks)
			return nil, err
		}
		w.acks = append(w.acks, e.replicate(b, file, c))
	}
	w.MD5 = sum.Sum(nil)
	return w, nil
}

func (e *Engine) writeChunk(ctx context.Context, b *Bucket, dek []byte, br *bufio.Reader, sum hash.Hash) (c store.Chunk, err error) {
	limit := b.ChunkSize
	room := crypt.SealedSize(limit)
	if br.Buffered() < crypt.Frame { // mały obiekt nie rezerwuje całego kawałka
		if _, err := br.Peek(crypt.Frame); err == io.EOF {
			room = int64(br.Buffered()) + crypt.Overhead
		}
	}
	if err := e.Cache.reserve(ctx, room, 2*time.Minute); err != nil {
		return c, err
	}
	defer e.Cache.unreserve(room)
	f, err := e.Cache.tmp()
	if err != nil {
		return c, err
	}
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	c.ID = crypt.ID()
	var cc *crypt.ChunkCipher
	if dek != nil {
		if cc, err = crypt.NewChunkCipher(dek, c.ID, 0); err != nil {
			return c, err
		}
	}
	hs := sha256.New()
	buf, out := make([]byte, crypt.Frame), make([]byte, 0, crypt.SealedFr)
	for i := int64(0); c.Size < limit; i++ {
		n, er := io.ReadFull(br, buf[:min(crypt.Frame, limit-c.Size)])
		if er != nil && er != io.EOF && er != io.ErrUnexpectedEOF {
			return c, er
		}
		last := er != nil || c.Size+int64(n) >= limit
		if !last {
			if _, pe := br.Peek(1); pe == io.EOF {
				last = true
			} else if pe != nil {
				return c, pe
			}
		}
		sum.Write(buf[:n])
		p := buf[:n]
		if cc != nil {
			p = cc.SealFrame(out[:0], p, i, last)
		}
		hs.Write(p)
		if _, err = f.Write(p); err != nil {
			return c, err
		}
		c.Size += int64(n)
		c.Sealed += int64(len(p))
		if last {
			break
		}
	}
	if err = f.Sync(); err != nil {
		return c, err
	}
	c.Sum = hex.EncodeToString(hs.Sum(nil))
	return c, e.Cache.add(c.ID, f.Name(), c.Sealed, len(b.Mirror), false)
}

// WaitAck czeka na liczbę kopii wymaganą przez tryb bucketu.
func (e *Engine) WaitAck(ctx context.Context, w *Written) error {
	// Limit dotyczy jednego kawałka, bo duży plik na wolnym dysku trwa długo.
	one := func(a func(context.Context) error) error {
		ctx, c := context.WithTimeout(ctx, 10*time.Minute)
		defer c()
		return a(ctx)
	}
	for _, a := range w.acks {
		if err := one(a); err != nil {
			return err
		}
	}
	return nil
}

// hold chroni kopie kawałka przed sprzątaniem, dopóki zapis trwa. Jeden duży
// plik może się wysyłać dłużej niż dobę, a w bazie pojawia się dopiero na końcu.
func (e *Engine) hold(id string) {
	e.heldMu.Lock()
	e.held[id] = struct{}{}
	e.heldMu.Unlock()
}

// Release kończy ochronę: kawałki są już w bazie albo zapis przepadł.
func (e *Engine) Release(cs []store.Chunk) {
	e.heldMu.Lock()
	defer e.heldMu.Unlock()
	for _, c := range cs {
		delete(e.held, c.ID)
	}
}

func (e *Engine) heldList() []string {
	e.heldMu.Lock()
	defer e.heldMu.Unlock()
	return slices.AppendSeq(make([]string, 0, len(e.held)), maps.Keys(e.held))
}

// Discard porzuca kawałki nieudanego zapisu; wysłane kopie posprząta gc.
func (e *Engine) Discard(cs []store.Chunk) {
	e.Release(cs)
	for _, c := range cs {
		e.Cache.drop(c.ID)
	}
}

// replicate startuje kopie kawałka i zwraca funkcję czekającą na potwierdzenie.
func (e *Engine) replicate(b *Bucket, file string, c store.Chunk) func(context.Context) error {
	ups := make([]*upload, len(b.Mirror))
	for i, slot := range b.Mirror {
		// Klient czeka na tę kopię, jeśli żadna inna nie potwierdzi szybciej.
		ups[i] = e.startUpload(b.Name, file, c.ID, c.Sealed, i, slot, b.Ack == "all" || !e.quickSlot(b, i, c))
	}
	need := 1
	switch b.Ack {
	case "fast":
		need = 0
	case "all":
		need = len(ups)
	}
	return func(ctx context.Context) error {
		if need == 0 {
			return nil
		}
		res := make(chan error, len(ups))
		for _, u := range ups {
			go func() {
				select {
				case <-u.done:
					res <- u.err
				case <-ctx.Done():
					res <- ctx.Err()
				}
			}()
		}
		ok := 0
		var errs []error
		for range ups {
			if err := <-res; err != nil {
				errs = append(errs, err)
			} else if ok++; ok >= need {
				return nil
			}
		}
		return fmt.Errorf("za mało kopii (%d z %d): %w", ok, need, errors.Join(errs...))
	}
}

// startUpload wysyła kawałek na jedną pozycję mirrora, najwyżej raz naraz.
func (e *Engine) startUpload(bucket, file, chunk string, size int64, slotNo int, slot []string, urgent bool) *upload {
	k := fmt.Sprintf("%s/%d", chunk, slotNo)
	e.upMu.Lock()
	defer e.upMu.Unlock()
	if u := e.ups[k]; u != nil {
		return u
	}
	u := &upload{done: make(chan struct{})}
	e.ups[k] = u
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		u.err = e.uploadSlot(bucket, file, chunk, size, slot, urgent)
		e.upMu.Lock()
		delete(e.ups, k)
		e.upMu.Unlock()
		close(u.done)
	}()
	return u
}

func (e *Engine) uploading() int { e.upMu.Lock(); defer e.upMu.Unlock(); return len(e.ups) }

func blobName(chunk string) string { return "data/" + chunk[:2] + "/" + chunk }

// quickSlot: czy poza pozycją skip jest inna, która wyśle kawałek od razu.
func (e *Engine) quickSlot(b *Bucket, skip int, c store.Chunk) bool {
	for i, s := range b.Mirror {
		if i != skip {
			if w := e.writable(b, c.ID, s, c.Sealed); len(w) > 0 && !w[0].packs(c.Sealed) {
				return true
			}
		}
	}
	return b.Ack == "fast" && skip > 0
}

func (e *Engine) uploadSlot(bucket, file, chunk string, size int64, slot []string, urgent bool) error {
	have, err := e.places(chunk)
	if err != nil {
		return err
	}
	for _, id := range slot {
		if _, ok := have[id]; ok {
			return nil
		}
	}
	err = provider.ErrOffline
	for _, id := range slot {
		if p := e.prov(id); p != nil && p.P.State == "" && p.Online() {
			err = provider.ErrFull // jest dysk, tylko bez miejsca
		}
	}
	b, err2 := e.Bucket(bucket)
	if err2 != nil {
		b = &Bucket{}
	}
	for _, p := range e.writable(b, file, slot, size) {
		if p.packs(size) {
			if err = e.packPut(p, bucket, chunk, size, urgent); err == nil || e.ctx.Err() != nil {
				e.drafted(chunk, p.ID)
				e.homes.set(file, slot, p.ID)
				return err
			}
			continue
		}
		var rid string
		rid, err = p.Put(e.ctx, blobName(chunk), size, func() (io.ReadCloser, error) { return e.sealedReader(e.ctx, chunk, size) })
		if err == nil {
			e.drafted(chunk, p.ID)
			e.mu.Lock()
			p.used += size
			e.mu.Unlock()
			err = e.putPlace(store.PlaceKey(chunk, p.ID), store.Place{Blob: blobName(chunk), Len: size, RID: rid})
			if err == nil {
				e.homes.set(file, slot, p.ID)
				e.Cache.copied(chunk)
			}
			return err
		}
	}
	return err
}

type placeReq struct {
	w    store.Write
	done chan error
}

func (e *Engine) putPlace(key string, p store.Place) error {
	r := placeReq{store.Write{Kind: store.KPlace, Key: key, Doc: p}, make(chan error, 1)}
	select {
	case e.placeCh <- r:
	case <-e.placeEnd:
		return e.S.Put(r.w)
	}
	select {
	case err := <-r.done:
		return err
	case <-e.placeEnd:
	}
	// Pętla skończyła pracę, zanim odebrała wpis albo tuż po tym. Kopia już
	// leży na dysku, więc zapisujemy ją sami; powtórka niczego nie zmienia.
	select {
	case err := <-r.done:
		return err
	default:
		return e.S.Put(r.w)
	}
}

// placeLoop skleja wpisy o kopiach w jedno zatwierdzenie bazy.
func (e *Engine) placeLoop() {
	defer close(e.placeEnd)
	for {
		var batch []placeReq
		select {
		case <-e.ctx.Done():
			for { // oczekujący nie mogą zawisnąć przy zamykaniu
				select {
				case r := <-e.placeCh:
					r.done <- e.S.Put(r.w)
				default:
					return
				}
			}
		case r := <-e.placeCh:
			batch = append(batch, r)
		}
		t := time.After(10 * time.Millisecond)
	fill:
		for len(batch) < 500 {
			select {
			case r := <-e.placeCh:
				batch = append(batch, r)
			case <-t:
				break fill
			}
		}
		ws := make([]store.Write, len(batch))
		for i, r := range batch {
			ws[i] = r.w
		}
		err := e.S.Put(ws...)
		for _, r := range batch {
			r.done <- err
		}
	}
}

func (e *Engine) places(chunk string) (map[string]store.Place, error) {
	rows, err := e.S.DB.Query(`SELECT provider,doc FROM places WHERE chunk=?`, chunk)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]store.Place{}
	for rows.Next() {
		var id string
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return nil, err
		}
		var p store.Place
		if err := unjson(b, &p); err != nil {
			return nil, err
		}
		m[id] = p
	}
	return m, rows.Err()
}

// PutObject zapisuje cały obiekt.
func (e *Engine) PutObject(ctx context.Context, b *Bucket, key, ctype string, meta map[string]string, r io.Reader, check func(*Written) error) (string, *store.Version, error) {
	return e.PutObjectIf(ctx, b, key, ctype, meta, r, check, nil)
}

// PutObjectIf dodatkowo sprawdza warunek w tej samej transakcji co zapis.
func (e *Engine) PutObjectIf(ctx context.Context, b *Bucket, key, ctype string, meta map[string]string, r io.Reader, check func(*Written) error, cond func(*sql.Tx) error) (string, *store.Version, error) {
	dek, wrapped := e.NewDEK(b)
	w, err := e.Write(ctx, b, crypt.ID(), dek, r)
	if err != nil {
		return "", nil, err
	}
	defer e.Release(w.Chunks)
	if check != nil {
		if err := check(w); err != nil {
			e.Discard(w.Chunks)
			return "", nil, err
		}
	}
	if err := e.WaitAck(ctx, w); err != nil {
		e.Discard(w.Chunks)
		return "", nil, err
	}
	v := &store.Version{Bucket: b.Name, Key: key, Size: w.Size, ETag: hex.EncodeToString(w.MD5), CType: ctype, Meta: meta, DEK: wrapped, Chunks: w.Chunks}
	refused := false
	vid, err := e.Commit(v, func(t *sql.Tx) error {
		if cond == nil {
			return nil
		}
		err := cond(t)
		refused = err != nil
		return err
	})
	if refused || errors.Is(err, ErrLimit) {
		e.Discard(w.Chunks)
	}
	if err == nil {
		e.Confirm(ctx, b)
	}
	return vid, v, err
}

// Confirm czeka, aż o zapisanym pliku wie drugi serwer. Sama kopia danych nie
// wystarcza: bez wpisu w bazie nikt nie wie, z czego złożyć plik.
func (e *Engine) Confirm(ctx context.Context, b *Bucket) {
	if b.Ack != "fast" {
		e.Peers.Confirm(ctx)
	}
}

// Commit publikuje wersję; dopiero teraz obiekt staje się widoczny.
func (e *Engine) Commit(v *store.Version, pre func(*sql.Tx) error) (string, error) {
	// Kopie i zmiany nazw nie przesyłają danych, ale też dopisują wersje.
	if b, err := e.Bucket(v.Bucket); err == nil && !v.Tomb {
		if u := e.friend(b.Owner); u != nil {
			if full, err := e.friendFull(u); err != nil {
				return "", err
			} else if full {
				return "", ErrLimit
			}
		}
	}
	vid := crypt.ID()
	v.MTime = e.S.Now()
	err := e.S.PutTx(pre, store.Write{Kind: store.KVersion, Key: vid, Doc: v})
	if err == nil {
		e.undraft(v.Chunks)
	}
	return vid, err
}

func (e *Engine) DeleteObject(bucket, key string) error {
	if _, _, err := e.S.Head(bucket, key); errors.Is(err, store.ErrNotFound) {
		return nil
	}
	_, err := e.Commit(&store.Version{Bucket: bucket, Key: key, Tomb: true}, nil)
	return err
}
