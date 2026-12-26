package files

import (
	"errors"
	"path/filepath"
	"testing"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/guard"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

func TestLoginLimit(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db"), "n")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	c, err := engine.OpenCache(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(s, c, crypt.Random(32))
	s.Put(store.Write{Kind: store.KS3Key, Key: "K", Doc: store.S3Key{ID: "K", Buckets: []string{"*"}, Read: true, Secret: e.Seal("s", s3api.SecretAAD("K"))}})
	try := func(svc, ip, id, pass string) error { _, err := Login(e, svc, ip, id, pass); return err }
	if err := try("sftp", "5.5.5.5:1", "K", "s"); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		try("webdav", "5.5.5.6", "", "") // samo pytanie o logowanie
	}
	for _, ip := range []string{"5.5.5.5:2", "5.5.5.6:2"} {
		for range 5 {
			if err := try("ftp", ip, "X", "zle"); !errors.Is(err, ErrLogin) {
				t.Fatal(ip, err)
			}
		}
	}
	var w guard.Wait
	if err := try("webdav", "5.5.5.6", "K", "s"); !errors.As(err, &w) {
		t.Fatal("inna usługa daje nowe próby", err)
	}
	if err := try("sftp", "5.5.5.5:3", "K", "s"); err != nil {
		t.Fatal("cudze błędy odcięły działające urządzenie", err)
	}
	if err := try("sftp", "5.5.5.7:3", "K", "s"); err != nil {
		t.Fatal(err)
	}
}
