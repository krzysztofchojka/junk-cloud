package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"
)

func env(t *testing.T) map[string]string {
	if os.Getenv("JC_LIVE") == "" {
		t.Skip("test na żywo: JC_LIVE=1")
	}
	f, err := os.Open("../../.env")
	if err != nil {
		t.Skip(err)
	}
	defer f.Close()
	m := map[string]string{}
	for s := bufio.NewScanner(f); s.Scan(); {
		if k, v, ok := strings.Cut(strings.TrimSpace(s.Text()), "="); ok && k[0] != '#' {
			m[k] = strings.Trim(v, `"'`)
		}
	}
	return m
}

func TestLocal(t *testing.T) {
	p := t.TempDir()
	d, _ := newLocal("id1", p, "jc", "1")
	if _, err := d.Ping(context.Background()); err == nil {
		t.Fatal("bez znacznika powinien odmówić")
	}
	if err := InitLocal("id1", p, "jc"); err != nil {
		t.Fatal(err)
	}
	if InitLocal("id2", p, "jc") == nil {
		t.Fatal("cudzy folder")
	}
	Contract(t, d)
	if _, err := d.Get(context.Background(), "../../etc/passwd", "", 0, 1); err == nil {
		t.Fatal("wyjście poza folder")
	}
}

func TestS3Live(t *testing.T) {
	t.Parallel()
	e := env(t)
	d, err := New("s3", "x", "test", map[string]string{"endpoint": e["S3_ENDPOINT"], "bucket": e["S3_BUCKET"], "region": e["S3_REGION"]},
		map[string]string{"access_key": e["S3_ACCESS_KEY"], "secret_key": e["S3_SECRET_KEY"]})
	if err != nil {
		t.Fatal(err)
	}
	Contract(t, d)
}

func TestFileJumpLive(t *testing.T) {
	for _, m := range []string{"api", "webdav"} {
		t.Run(m, func(t *testing.T) {
			t.Parallel()
			e := env(t)
			d, err := New("filejump", "x", e["FILEJUMP_TEST_FOLDER"]+"/drv-"+m, map[string]string{"method_put": m, "method_get": m},
				map[string]string{"token": e["FILEJUMP_API_TOKEN"], "webdav_user": e["FILEJUMP_WEBDAV_USER"], "webdav_token": e["FILEJUMP_WEBDAV_TOKEN"]})
			if err != nil {
				t.Fatal(err)
			}
			Contract(t, d)
			for _, s := range d.(Methoder).Methods() {
				if s.Fails > 0 {
					t.Error("metoda zawiodła:", s)
				}
			}
		})
	}
}

func TestChooser(t *testing.T) {
	c := newChooser("put", "", "a", "b")
	n := 0
	for range 5 {
		if err := c.run(context.Background(), 0, func(m string) error {
			if m == "a" {
				n++
				return errors.New("x")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if n != 3 {
		t.Fatal("a powinno być odstawione po 3 błędach, było prób:", n)
	}
}

// fałszywa strefa bunny.net
func TestBunny(t *testing.T) {
	m := map[string][]byte{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/storagezone" && r.Header.Get("AccessKey") == "konto" {
			io.WriteString(w, `[{"Name":"Strefa","Password":"haslo","StorageHostname":"x.example"}]`)
			return
		}
		if r.Header.Get("AccessKey") != "haslo" {
			w.WriteHeader(401)
			return
		}
		p := r.URL.Path
		b, ok := m[p]
		switch {
		case r.Method == "PUT":
			b, _ := io.ReadAll(r.Body)
			s := sha256.Sum256(b)
			if r.Header.Get("Checksum") != strings.ToUpper(hex.EncodeToString(s[:])) {
				w.WriteHeader(400)
				return
			}
			m[p] = b
			w.WriteHeader(201)
		case strings.HasSuffix(p, "/"):
			io.WriteString(w, "[")
			sep := ""
			for k := range m {
				if path.Dir(k)+"/" == p {
					fmt.Fprintf(w, `%s{"ObjectName":%q,"IsDirectory":false}`, sep, path.Base(k))
					sep = ","
				}
			}
			io.WriteString(w, "]")
		case !ok:
			w.WriteHeader(404)
		case r.Method == "DELETE":
			delete(m, p)
		default:
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
		}
	}))
	defer srv.Close()
	d, err := New("bunny", "x", "jc", map[string]string{"zone": "strefa", "host": srv.URL}, map[string]string{"password": "haslo"})
	if err != nil {
		t.Fatal(err)
	}
	Contract(t, d)
	for _, n := range []string{"", ".", "data/"} {
		if d.Delete(context.Background(), n, "") == nil {
			t.Fatal("usuwanie folderu powinno być zablokowane:", n)
		}
	}
	BunnyAPI = srv.URL
	if p, h, err := BunnyZone(context.Background(), "konto", "strefa"); err != nil || p != "haslo" || h != "x.example" {
		t.Fatal(p, h, err)
	}
	if _, _, err := BunnyZone(context.Background(), "konto", "inna"); err == nil || !strings.Contains(err.Error(), "Strefa") {
		t.Fatal(err)
	}
}

// Samba z testowego serwera: JC_SMB=host/udział, JC_SMB_USER, JC_SMB_PASS.
func TestSMBLive(t *testing.T) {
	h, share, ok := strings.Cut(os.Getenv("JC_SMB"), "/")
	if !ok {
		t.Skip("test na żywo: JC_SMB")
	}
	d, err := New("smb", "x", "jc/test", map[string]string{"host": h, "share": share, "user": os.Getenv("JC_SMB_USER")}, map[string]string{"password": os.Getenv("JC_SMB_PASS")})
	if err != nil {
		t.Fatal(err)
	}
	Contract(t, d)
	u, err := d.Ping(context.Background())
	t.Log(u, err)
	if u.Limit == 0 {
		t.Fatal("brak pomiaru miejsca")
	}
}
