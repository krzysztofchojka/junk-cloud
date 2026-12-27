package engine

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

func (r *rig) count(q string, a ...any) (n int) {
	r.t.Helper()
	if err := r.e.S.DB.QueryRow(q, a...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return
}

func (r *rig) soon(what string, f func() bool) {
	r.t.Helper()
	for range 200 {
		if f() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	r.t.Fatal("nie doczekałem się: " + what)
}

// Wysyłka trwająca ponad dobę nie może stracić swojego początku.
func TestLongUploadSurvivesGC(t *testing.T) {
	r := newRig(t, 100<<20)
	b := r.bucket("x", "safe", []string{"A"})
	d := crypt.Random(1 << 20)
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, _, err := r.e.PutObject(context.Background(), b, "duzy", "", nil, pr, nil)
		done <- err
	}()
	pw.Write(d[:900<<10])
	r.soon("początek na dysku", func() bool { return r.count(`SELECT COUNT(*) FROM places`) >= 3 })
	if err := r.e.GC(time.Now().Add(25 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT COUNT(*) FROM places`); n < 3 {
		t.Fatal("sprzątanie usunęło kawałki trwającej wysyłki", n)
	}
	pw.Write(d[900<<10:])
	pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := len(r.e.heldList()); n != 0 {
		t.Fatal("zapis się skończył, a ochrona została", n)
	}
	for _, id := range chunksOf(r) {
		r.e.Cache.drop(id) // czytamy z dysku, nie z cache
	}
	_, v, err := r.e.Head(context.Background(), b, "duzy")
	if err != nil {
		t.Fatal(err)
	}
	rd, err := r.e.Open(b, v, 0, v.Size)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	if g, err := io.ReadAll(rd); err != nil || !bytes.Equal(g, d) {
		t.Fatal("treść", err)
	}
}

func chunksOf(r *rig) (o []string) {
	rows, err := r.e.S.DB.Query(`SELECT chunk FROM chunks`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		rows.Scan(&s)
		o = append(o, s)
	}
	return
}

// Przerwane i odrzucone zapisy nadal mają być sprzątane.
func TestAbandonedIsCleaned(t *testing.T) {
	r := newRig(t, 100<<20)
	b := r.bucket("x", "safe", []string{"A"})
	pr, pw := io.Pipe()
	go func() {
		pw.Write(crypt.Random(600 << 10))
		r.soon("kopie", func() bool { return r.count(`SELECT COUNT(*) FROM places`) >= 2 })
		pw.CloseWithError(errors.New("zerwane"))
	}()
	if _, _, err := r.e.PutObject(context.Background(), b, "a", "", nil, pr, nil); err == nil {
		t.Fatal("zerwana wysyłka przeszła")
	}
	no := errors.New("nie")
	if _, _, err := r.e.PutObjectIf(context.Background(), b, "b", "", nil, bytes.NewReader(crypt.Random(300<<10)), nil, func(*sql.Tx) error { return no }); !errors.Is(err, no) {
		t.Fatal(err)
	}
	if n := len(r.e.heldList()); n != 0 {
		t.Fatal("ochrona porzuconych", n)
	}
	r.soon("koniec wysyłek", func() bool { return r.e.uploading() == 0 })
	if err := r.e.GC(time.Now().Add(25 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT COUNT(*) FROM places`); n != 0 {
		t.Fatal("zostały śmieci", n)
	}
}

// Paczka z kawałkiem bez pliku może być częścią wysyłki na innym node.
func TestRepackLeavesUnsavedAlone(t *testing.T) {
	r := newRig(t, 100<<20)
	c := crypt.ID()
	k := store.PlaceKey(c, "A")
	r.e.S.Put(store.Write{Kind: store.KPlace, Key: k, Doc: store.Place{Blob: "data/aa/paczka", Len: 10, Pack: 1000}})
	if err := r.e.repack(); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT COUNT(*) FROM delq`); n != 0 {
		t.Fatal("paczka trwającej wysyłki poszła do usunięcia")
	}
}
