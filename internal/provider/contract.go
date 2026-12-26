package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"time"
)

type tester interface {
	Helper()
	Fatal(...any)
}

// Contract to zachowanie wymagane od każdego sterownika.
func Contract(t tester, d Driver) {
	ctx, c := context.WithTimeout(context.Background(), 100*time.Second)
	defer c()
	if _, err := d.Ping(ctx); err != nil {
		t.Fatal("ping", err)
	}
	b := make([]byte, 300<<10)
	rand.Read(b)
	n := "contract/" + rand.Text()
	body := func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	if _, err := d.Put(ctx, n, int64(len(b)), body); err != nil { // powtórzony zapis nie może zostawić dubletu
		t.Fatal("put", err)
	}
	rid, err := d.Put(ctx, n, int64(len(b)), body)
	if err != nil {
		t.Fatal("put", err)
	}
	for _, id := range []string{rid, ""} { // bez rid: odtwarzanie po samej nazwie
		r, err := d.Get(ctx, n, id, 1000, 70000)
		if err != nil {
			t.Fatal("get", err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || !bytes.Equal(got, b[1000:71000]) {
			t.Fatal("zła treść", len(got), err)
		}
	}
	l, err := d.List(ctx, "contract")
	if err != nil || !strings.Contains(strings.Join(l, " "), n[9:]) {
		t.Fatal("list", l, err)
	}
	if err := d.Delete(ctx, n, rid); err != nil {
		t.Fatal("delete", err)
	}
	if r, err := d.Get(ctx, n, "", 0, 10); !errors.Is(err, ErrNotExist) {
		if err == nil {
			r.Close()
		}
		t.Fatal("po usunięciu oczekiwano ErrNotExist:", err)
	}
	if l, err := d.List(ctx, "nie-ma-takiego"); err != nil || len(l) != 0 {
		t.Fatal("list pustego", l, err)
	}
}
