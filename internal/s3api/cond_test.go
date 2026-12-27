package s3api

import (
	"bytes"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7"

	"junkcloud/internal/store"
)

// gate wypuszcza ostatni bajt dopiero, gdy wszystkie wysyłki już trwają.
type gate struct {
	r  *bytes.Reader
	wg *sync.WaitGroup
	on bool
}

func (g *gate) Read(p []byte) (int, error) {
	if !g.on && g.r.Len() <= 1 {
		g.on = true
		g.wg.Done()
		g.wg.Wait()
	}
	if !g.on {
		p = p[:min(len(p), g.r.Len()-1)]
	}
	return g.r.Read(p)
}

// Z wielu równoczesnych "utwórz, jeśli nie ma" na jednym serwerze udaje się jedno.
func TestCreateOnlyOnce(t *testing.T) {
	_, client := setup(t)
	m := client(store.S3Key{Buckets: []string{"*"}, Read: true, Write: true, Delete: true})
	const n = 6
	var all, wg sync.WaitGroup
	var won atomic.Int32
	wg.Add(n)
	for i := range n {
		all.Go(func() {
			d := bytes.Repeat([]byte{byte('a' + i)}, 200<<10)
			o := minio.PutObjectOptions{DisableContentSha256: true}
			o.SetMatchETagExcept("*")
			_, err := m.PutObject(context.Background(), "jeden", "blokada", &gate{r: bytes.NewReader(d), wg: &wg}, int64(len(d)), o)
			if err == nil {
				won.Add(1)
			} else if c := minio.ToErrorResponse(err).Code; c != "PreconditionFailed" {
				t.Error(i, c, err)
			}
		})
	}
	all.Wait()
	if won.Load() != 1 {
		t.Fatal("udanych zapisów:", won.Load())
	}
	r, _ := m.GetObject(context.Background(), "jeden", "blokada", minio.GetObjectOptions{})
	if d, err := io.ReadAll(r); err != nil || len(d) != 200<<10 {
		t.Fatal(len(d), err)
	}
}
