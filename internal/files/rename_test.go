package files

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/provider"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

func TestRenameOntoItself(t *testing.T) {
	dir, key := t.TempDir(), crypt.Random(32)
	s, err := store.Open(filepath.Join(dir, "db"), "n")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := engine.OpenCache(filepath.Join(dir, "c"), 10<<20)
	e := engine.New(s, c, key)
	s.OnChange = e.Changed
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(func() { stop(); e.Wait(); s.Close() })
	e.Start(ctx)
	d := filepath.Join(dir, "d")
	os.Mkdir(d, 0o700)
	provider.InitLocal("p", d, "")
	s.Put(store.Write{Kind: store.KProvider, Key: "p", Doc: store.Provider{ID: "p", Name: "p", Type: "local", Node: "n", Params: map[string]string{"path": d, "reserve": "1"}}},
		store.Write{Kind: store.KBucket, Key: "b", Doc: store.Bucket{Name: "b", Mirror: [][]string{{"p"}}, Ack: "safe", ChunkSize: 1 << 20, Share: []string{"sftp"}}},
		store.Write{Kind: store.KS3Key, Key: "K", Doc: store.S3Key{ID: "K", Buckets: []string{"*"}, Read: true, Write: true, Delete: true, Secret: e.Seal("s", s3api.SecretAAD("K"))}})
	f, err := Login(e, "sftp", "127.0.0.1", "K", "s")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := e.Bucket("b")
	if _, _, err := e.PutObject(ctx, b, "f/x", "", nil, bytes.NewReader([]byte("dane")), nil); err != nil {
		t.Fatal(err)
	}
	x, stop2 := context.WithTimeout(ctx, 5*time.Second)
	defer stop2()
	for _, p := range [][2]string{{"/b/f/x", "/b/f/x"}, {"/b/f", "/b/f"}, {"/b/f", "/b/f/pod"}} {
		f.Rename(x, p[0], p[1])
	}
	r, err := f.OpenFile(x, "/b/f/x", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal("zmiana nazwy na tę samą usunęła plik:", err)
	}
	if g, _ := io.ReadAll(r); string(g) != "dane" {
		t.Fatal(string(g))
	}
}
