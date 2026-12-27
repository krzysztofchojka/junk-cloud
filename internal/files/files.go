// Package files pokazuje buckety jako drzewo folderów. Korzystają z niego
// WebDAV, SFTP i Samba. Login i hasło to klucz S3, więc obowiązują te same
// uprawnienia, a widać tylko buckety wystawione dla danej usługi.
package files

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"junkcloud/internal/engine"
	"junkcloud/internal/guard"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

// ErrLogin nie zdradza, czy zły był klucz, czy sekret.
var ErrLogin = errors.New("zły klucz lub sekret, albo klucz jest wstrzymany")

// FS to widok jednego zalogowanego klucza. svc: webdav | sftp | smb.
type FS struct {
	e   *engine.Engine
	id  string
	svc string
}

// tries jest wspólne dla SFTP, Samby i WebDAV, więc zmiana usługi nie daje
// nowych prób. Kluczy się nie blokuje: sekret jest losowy, a blokadą obcy
// mógłby zatrzymać działającą aplikację.
var tries = guard.New()

// Login sprawdza klucz S3 podany jako login i hasło. addr to adres klienta.
func Login(e *engine.Engine, svc, addr, id, pass string) (*FS, error) {
	if id == "" && pass == "" { // klienci WebDAV pytają najpierw bez hasła
		return nil, ErrLogin
	}
	return LoginBy(e, svc, addr, id, func(sec string) bool { return subtle.ConstantTimeCompare([]byte(sec), []byte(pass)) == 1 })
}

// LoginBy jest dla protokołów, które nie przesyłają hasła, tylko dowód jego
// znajomości.
func LoginBy(e *engine.Engine, svc, addr, id string, proof func(secret string) bool) (*FS, error) {
	ip := guard.Net(addr)
	// Za jednym adresem może stać kilka urządzeń: to, które już się logowało,
	// działa dalej, gdy inne powtarza stare hasło.
	seen := tries.Trusted(id, ip)
	if err := tries.Check(ip); err != nil && !seen {
		return nil, err
	}
	f, err := login(e, svc, id, proof)
	if err != nil {
		if tries.Fail(ip, guard.PerIP) {
			e.S.Event("warn", "logowanie", "za dużo nieudanych prób %s z %s, kolejne z coraz dłuższą przerwą", svc, strings.TrimPrefix(ip, "ip/"))
		}
		return nil, err
	}
	if !seen { // WebDAV loguje się przy każdym żądaniu
		tries.OK(ip)
		tries.Trust(id, ip)
	}
	return f, nil
}

func login(e *engine.Engine, svc, id string, proof func(string) bool) (*FS, error) {
	k, err := s3api.Key(e, id)
	var sec string
	if id == "" || err != nil || e.Unseal(k.Secret, s3api.SecretAAD(id), &sec) != nil ||
		!proof(sec) || !s3api.Active(k) || !k.For(svc) {
		return nil, ErrLogin
	}
	return &FS{e, id, svc}, nil
}

// key czyta uprawnienia na nowo przy każdej operacji, żeby zmiana klucza
// działała też w otwartych sesjach.
func (f *FS) key() *store.S3Key {
	k, err := s3api.Key(f.e, f.id)
	if err != nil || !s3api.Active(k) || !k.For(f.svc) {
		return &store.S3Key{}
	}
	return k
}

func (f *FS) buckets(k *store.S3Key) []*engine.Bucket {
	var o []*engine.Bucket
	for _, b := range f.e.Buckets() {
		if s3api.Allowed(k, b.Name) && slices.Contains(b.Share, f.svc) {
			o = append(o, b)
		}
	}
	return o
}

// Home to folder startowy: jedyny widoczny bucket albo katalog główny.
func (f *FS) Home() string {
	if l := f.buckets(f.key()); len(l) == 1 {
		return "/" + l[0].Name
	}
	return "/"
}

type sizeKey struct{}

// WithSize przekazuje zapowiedziany rozmiar zapisu; krótszy zostanie odrzucony.
func WithSize(ctx context.Context, n int64) context.Context {
	return context.WithValue(ctx, sizeKey{}, n)
}

type info struct {
	name string
	size int64
	mt   time.Time
	dir  bool
	etag string
	ct   string
}

func (i info) Name() string       { return i.name }
func (i info) Size() int64        { return i.size }
func (i info) ModTime() time.Time { return i.mt }
func (i info) IsDir() bool        { return i.dir }
func (i info) Sys() any           { return nil }
func (i info) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (i info) ETag(context.Context) (string, error) { return `"` + i.etag + `"`, nil }
func (i info) ContentType(context.Context) (string, error) {
	if i.ct == "" {
		return "application/octet-stream", nil
	}
	return i.ct, nil
}

// split sprawdza dostęp i dzieli ścieżkę na bucket i klucz.
func (f *FS) split(name string) (*engine.Bucket, string, *access, error) {
	k := &access{f.key()}
	name = strings.Trim(path.Clean("/"+name), "/")
	if name == "" {
		return nil, "", k, nil
	}
	bn, key, _ := strings.Cut(name, "/")
	for _, b := range f.buckets(k.S3Key) {
		if b.Name == bn {
			return b, key, k, nil
		}
	}
	return nil, "", nil, os.ErrNotExist
}

type access struct{ *store.S3Key }

// inside: klucz leży w dozwolonym folderze; visible: także foldery po drodze do niego.
func (k *access) inside(key string) bool { return strings.HasPrefix(key, k.Prefix) }
func (k *access) visible(key string) bool {
	return k.inside(key) || k.inside(key+"/") || strings.HasPrefix(k.Prefix, key+"/") || key == ""
}

func (f *FS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	b, key, k, err := f.split(name)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return info{name: "/", dir: true, mt: time.Unix(0, 0)}, nil
	}
	if key == "" {
		return info{name: b.Name, dir: true, mt: time.UnixMilli(b.Created)}, nil
	}
	if !k.visible(key) {
		return nil, os.ErrPermission
	}
	if _, v, err := f.e.S.Head(b.Name, key); err == nil && k.inside(key) {
		return info{path.Base(key), v.Size, store.HLCTime(v.MTime), false, v.ETag, v.CType}, nil
	}
	l, err := f.e.S.ListAfter(b.Name, key+"/", "", 1)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, os.ErrNotExist
	}
	return info{name: path.Base(key), dir: true, mt: l[0].MTime}, nil
}

func (f *FS) Mkdir(ctx context.Context, name string, _ os.FileMode) error {
	b, key, k, err := f.split(name)
	if err != nil {
		return err
	}
	if b == nil || key == "" || !k.Write || !k.inside(key+"/") {
		return os.ErrPermission
	}
	if _, err := f.Stat(ctx, name); err == nil {
		return os.ErrExist
	}
	_, _, err = f.e.PutObject(ctx, b, key+"/", "application/x-directory", nil, strings.NewReader(""), nil)
	return err
}

// each przechodzi po obiekcie albo całym folderze.
func (f *FS) each(b *engine.Bucket, k *access, key string, fn func(k, vid string) error) error {
	if key == "" {
		return os.ErrPermission // całego bucketu nie da się usunąć ani przenieść
	}
	n := 0
	if vid, _, err := f.e.S.Head(b.Name, key); err == nil && k.inside(key) {
		n++
		if err := fn(key, vid); err != nil {
			return err
		}
	}
	for after := ""; ; {
		l, err := f.e.S.ListAfter(b.Name, key+"/", after, 500)
		if err != nil {
			return err
		}
		if len(l) == 0 {
			break
		}
		for _, x := range l {
			after = x.Key
			if !k.inside(x.Key) {
				return os.ErrPermission
			}
			n++
			if err := fn(x.Key, x.VID); err != nil {
				return err
			}
		}
	}
	if n == 0 {
		return os.ErrNotExist
	}
	return nil
}

func (f *FS) RemoveAll(ctx context.Context, name string) error {
	b, key, k, err := f.split(name)
	if err != nil {
		return err
	}
	if b == nil || !k.Delete {
		return os.ErrPermission
	}
	return f.each(b, k, key, func(x, _ string) error { return f.e.DeleteObject(b.Name, x) })
}

// Remove usuwa jeden plik (dir=false) albo pusty folder (dir=true).
func (f *FS) Remove(ctx context.Context, name string, dir bool) error {
	b, key, k, err := f.split(name)
	if err != nil {
		return err
	}
	if b == nil || key == "" || !k.Delete || !k.inside(key) {
		return os.ErrPermission
	}
	if !dir {
		if _, _, err := f.e.S.Head(b.Name, key); err != nil {
			return os.ErrNotExist
		}
		return f.e.DeleteObject(b.Name, key)
	}
	l, err := f.e.S.ListAfter(b.Name, key+"/", "", 2)
	if err != nil {
		return err
	}
	for _, x := range l {
		if x.Key != key+"/" {
			return errors.New("folder nie jest pusty")
		}
	}
	// Folder bez znacznika zniknął razem z ostatnim plikiem.
	return f.e.DeleteObject(b.Name, key+"/")
}

func (f *FS) Rename(ctx context.Context, from, to string) error {
	b, key, k, err := f.split(from)
	if err != nil {
		return err
	}
	b2, key2, _, err := f.split(to)
	if err != nil {
		return err
	}
	if b == nil || b2 == nil || key2 == "" || !k.Read || !k.Write || !k.Delete || !k.inside(key2) {
		return os.ErrPermission
	}
	if b.Name != b2.Name {
		return errors.New("przenoszenie między bucketami: użyj kopiowania")
	}
	if key2 == key {
		return nil // bez tego usunęlibyśmy właśnie zapisany plik
	}
	if strings.HasPrefix(key2, key+"/") {
		return errors.New("nie można przenieść folderu do niego samego")
	}
	return f.each(b, k, key, func(x, vid string) error {
		var v store.Version
		if err := f.e.S.Get(store.KVersion, vid, &v); err != nil {
			return err
		}
		v.Key = key2 + strings.TrimPrefix(x, key)
		if _, err := f.e.Commit(&v, nil); err != nil {
			return err
		}
		return f.e.DeleteObject(b.Name, x)
	})
}

func (f *FS) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (File, error) {
	b, key, k, err := f.split(name)
	if err != nil {
		return nil, err
	}
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE) != 0 {
		if b == nil || key == "" || !k.Write || !k.inside(key) {
			return nil, os.ErrPermission
		}
		return newUpload(ctx, f, b, key), nil
	}
	i, err := f.Stat(ctx, name)
	if err != nil {
		return nil, err
	}
	if !k.Read {
		return nil, os.ErrPermission
	}
	o := &file{f: f, b: b, key: key, k: k, i: i.(info)}
	if !o.i.dir {
		if _, o.v, err = f.e.S.Head(b.Name, key); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// File spełnia też webdav.File. Zapis staje się plikiem dopiero w Close.
type File interface {
	io.ReadWriteSeeker
	io.Closer
	Readdir(int) ([]fs.FileInfo, error)
	Stat() (fs.FileInfo, error)
	// TransferError oznacza przerwany zapis: Close porzuci dane.
	TransferError(error)
}

type file struct {
	f   *FS
	b   *engine.Bucket
	key string
	k   *access
	i   info
	v   *store.Version
	pos int64
	r   *engine.Reader
	ls  []fs.FileInfo
	got bool
}

func (o *file) TransferError(error)        {}
func (o *file) Stat() (fs.FileInfo, error) { return o.i, nil }
func (o *file) Write([]byte) (int, error)  { return 0, os.ErrPermission }

func (o *file) Close() error {
	if o.r != nil {
		o.r.Close()
		o.r = nil
	}
	return nil
}

func (o *file) Read(p []byte) (int, error) {
	if o.v == nil {
		return 0, os.ErrInvalid
	}
	if o.pos >= o.v.Size {
		return 0, io.EOF
	}
	if o.r == nil {
		r, err := o.f.e.Open(o.b, o.v, o.pos, o.v.Size-o.pos)
		if err != nil {
			return 0, err
		}
		o.r = r
	}
	n, err := o.r.Read(p)
	o.pos += int64(n)
	return n, err
}

func (o *file) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += o.pos
	case io.SeekEnd:
		off += o.i.size
	}
	if off < 0 {
		return 0, os.ErrInvalid
	}
	if off != o.pos {
		o.Close()
		o.pos = off
	}
	return off, nil
}

func (o *file) Readdir(n int) ([]fs.FileInfo, error) {
	if !o.i.dir {
		return nil, os.ErrInvalid
	}
	if !o.got {
		o.got = true
		if err := o.list(); err != nil {
			return nil, err
		}
	}
	if n <= 0 {
		l := o.ls
		o.ls = nil
		return l, nil
	}
	if len(o.ls) == 0 {
		return nil, io.EOF
	}
	n = min(n, len(o.ls))
	l := o.ls[:n]
	o.ls = o.ls[n:]
	return l, nil
}

func (o *file) list() error {
	if o.b == nil {
		for _, b := range o.f.buckets(o.k.S3Key) {
			o.ls = append(o.ls, info{name: b.Name, dir: true, mt: time.UnixMilli(b.Created)})
		}
		return nil
	}
	pre := ""
	if o.key != "" {
		pre = o.key + "/"
	}
	for after := ""; ; {
		l, err := o.f.e.S.ListAfter(o.b.Name, pre, after, 1000)
		if err != nil {
			return err
		}
		if len(l) == 0 {
			return nil
		}
		for _, x := range l {
			after = x.Key
			rest := x.Key[len(pre):]
			if d, _, sub := strings.Cut(rest, "/"); sub {
				if d != "" && o.k.visible(pre+d) {
					o.ls = append(o.ls, info{name: d, dir: true, mt: x.MTime})
				}
				after = pre + d + "/\U0010FFFF" // pomiń resztę folderu
				break
			}
			if rest != "" && o.k.inside(x.Key) {
				o.ls = append(o.ls, info{name: rest, size: x.Size, mt: x.MTime, etag: x.ETag})
			}
		}
	}
}

// upload przekazuje zapis strumieniem do silnika.
type upload struct {
	w    *io.PipeWriter
	done chan struct{}
	err  error
	i    info
	want int64
	n    int64
	once sync.Once
}

func newUpload(ctx context.Context, f *FS, b *engine.Bucket, key string) *upload {
	pr, pw := io.Pipe()
	u := &upload{w: pw, done: make(chan struct{}), i: info{name: path.Base(key), mt: time.Now()}, want: -1}
	if n, ok := ctx.Value(sizeKey{}).(int64); ok {
		u.want = n
	}
	go func() {
		defer close(u.done)
		_, v, err := f.e.PutObject(engine.WithSize(ctx, u.want), b, key, "", nil, pr, func(w *engine.Written) error { return s3api.Quota(f.e, b, key, w.Size) })
		if err != nil {
			pr.CloseWithError(err)
			u.err = err
			return
		}
		u.i.size, u.i.etag, u.i.mt = v.Size, v.ETag, store.HLCTime(v.MTime)
	}()
	return u
}

func (u *upload) Write(p []byte) (int, error) { n, err := u.w.Write(p); u.n += int64(n); return n, err }

// finish kończy zapis; ucięta wysyłka nie może stać się plikiem.
func (u *upload) finish() error {
	u.once.Do(func() {
		if u.want >= 0 && u.n != u.want {
			u.w.CloseWithError(io.ErrUnexpectedEOF)
		} else {
			u.w.Close()
		}
	})
	<-u.done
	return u.err
}

func (u *upload) TransferError(err error) {
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	u.once.Do(func() { u.w.CloseWithError(err) })
}
func (u *upload) Close() error                       { return u.finish() }
func (u *upload) Stat() (fs.FileInfo, error)         { err := u.finish(); return u.i, err }
func (u *upload) Read([]byte) (int, error)           { return 0, os.ErrInvalid }
func (u *upload) Seek(int64, int) (int64, error)     { return 0, os.ErrInvalid }
func (u *upload) Readdir(int) ([]fs.FileInfo, error) { return nil, os.ErrInvalid }

// Can mówi, czy pod tą nazwą wolno czytać spis (write=false) albo zapisywać.
func (f *FS) Can(name string, write bool) bool {
	b, key, k, err := f.split(name)
	if err != nil || b == nil {
		return false
	}
	if write {
		return key != "" && k.Write && k.inside(key)
	}
	return k.visible(key)
}

func (f *FS) CanRead(name string) bool {
	b, key, k, err := f.split(name)
	return err == nil && b != nil && k.Read && k.inside(key)
}

func (f *FS) CanDelete(name string) bool {
	b, key, k, err := f.split(name)
	return err == nil && b != nil && key != "" && k.Delete && k.inside(key)
}

// Same: to ten sam klucz.
func (f *FS) Same(x *FS) bool { return f.id == x.id }

// NoRoom: zapis odrzucił limit miejsca.
func NoRoom(err error) bool { return errors.Is(err, engine.ErrLimit) || s3api.NoRoom(err) }

// Space podaje wielkość i wolne miejsce bucketu dla programów, które o to
// pytają. Bez limitu bucketu to umowne liczby: dyski mają różne limity, a
// zbyt mała wartość zablokowałaby kopiowanie.
func (f *FS) Space(bucket string) (total, free int64) {
	const big = 8 << 40
	b, err := f.e.Bucket(bucket)
	if err != nil {
		return 0, 0
	}
	o, _ := f.e.S.Objects()
	used := o[bucket].Bytes
	if total = big + used; b.Quota > 0 {
		total = b.Quota
	}
	return total, max(0, total-used)
}
