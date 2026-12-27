// Package vault to strona gościa: komputer znajomego przechowuje cudze,
// zaszyfrowane kawałki i nic o nich nie wie. Nie ma tu bazy junk-cloud, kluczy
// ani nazw plików.
package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/time/rate"

	"junkcloud/internal/cluster"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
	"junkcloud/internal/update"
)

// Settings leżą w guest.json obok klucza tego komputera.
type Settings struct {
	Name     string `json:"name"`     // nazwa nadana przez właściciela sieci
	Provider string `json:"provider"` // ID dysku w sieci
	Path     string `json:"path"`
	Quota    int64  `json:"quota"` // bajty
	RateBps  int64  `json:"rate_bps,omitempty"`
	Paused   bool   `json:"paused,omitempty"`
	Leaving  bool   `json:"leaving,omitempty"`
	// Manual: znajomy sam aktualizuje program, właściciel sieci nie może.
	Manual bool           `json:"manual,omitempty"`
	Peers  []cluster.Peer `json:"peers"`
	User   store.User     `json:"user"`            // hasło lokalnego panelu
	More   []Disk         `json:"disks,omitempty"` // kolejne dyski; pierwszy opisują Provider, Path i Quota
}

// Disk to jeden dysk (folder) oddany sieci.
type Disk struct {
	Provider string `json:"provider"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Quota    int64  `json:"quota"`
	Leaving  bool   `json:"leaving,omitempty"` // wycofywany
}

func (s Settings) disks() []Disk {
	return append([]Disk{{Provider: s.Provider, Name: s.Name, Path: s.Path, Quota: s.Quota}}, s.More...)
}

func (s Settings) disk(id string) (Disk, bool) {
	for _, d := range s.disks() {
		if d.Provider == id {
			return d, true
		}
	}
	return Disk{}, false
}

// drive to stan jednego dysku w czasie pracy; pilnuje go Vault.mu.
type drive struct {
	id      string
	path    string
	disk    provider.Driver
	used    int64
	files   int64
	counted bool
	lastErr string
	broken  bool      // ostatni zapis się nie udał albo nie było jeszcze żadnego
	asked   time.Time // od kiedy panel czeka na odpowiedź dysku
	usage   provider.Usage
}

func newDrive(d Disk) (*drive, error) {
	l, err := provider.Local(d.Provider, d.Path, Root(d.Provider))
	return &drive{id: d.Provider, path: d.Path, disk: l, broken: true}, err
}

// Day to ruch jednego dnia: In = przyjęte, Out = oddane.
type Day struct {
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

type stats struct {
	Since  int64          `json:"since"`
	In     int64          `json:"in"`
	Out    int64          `json:"out"`
	Writes int64          `json:"writes"`
	Reads  int64          `json:"reads"`
	Days   map[string]Day `json:"days"`
}

type Vault struct {
	Version string
	dir     string // folder z guest.json i stats.json

	mu      sync.Mutex
	set     Settings
	st      stats
	drives  []*drive
	last    time.Time // ostatnia operacja
	speed   [2]meter
	bps     *rate.Limiter
	started time.Time
	guest   *cluster.Guest
	dirty   bool
	up      *update.Target
	healthy sync.Once
	disks   sync.Mutex // jedna zmiana listy dysków naraz
}

// Root to podfolder w wybranym folderze. Osobny dla każdego dysku sieci, żeby
// nowe zaproszenie nie pomieszało się ze starymi danymi.
func Root(prov string) string { return "junk-cloud-skarbiec/" + prov }

const (
	MinQuota = 1 << 30
	maxBlob  = 1 << 30 // kawałek ma najwyżej 256 MiB
)

func save(p string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return provider.WriteFile(p, strings.NewReader(string(b)), int64(len(b)))
}

// Create zakłada folder i ustawienia. Komunikat o prawach mówi, co zrobić.
func Create(dir string, s Settings) error {
	if err := prepare(s); err != nil {
		return err
	}
	return save(filepath.Join(dir, "guest.json"), s)
}

func prepare(s Settings) error {
	if !filepath.IsAbs(s.Path) {
		return errors.New("podaj pełną ścieżkę folderu, np. /mnt/dysk")
	}
	if s.Quota < MinQuota {
		return errors.New("limit miejsca: co najmniej 1 GB")
	}
	err := provider.InitLocal(s.Provider, s.Path, Root(s.Provider))
	if errors.Is(err, fs.ErrPermission) {
		return errors.New(noWrite(s.Path))
	}
	return err
}

// noWrite podpowiada naprawę pasującą do systemu plików: exFAT, FAT i NTFS nie
// pamiętają właściciela, więc chown nic tam nie da.
func noWrite(path string) string {
	m := "program nie może pisać w " + path + ". "
	if ownerless(path) {
		return m + fmt.Sprintf("Ten dysk ma exFAT, FAT albo NTFS, więc prawa ustala się przy montowaniu: dodaj w /etc/fstab opcje uid=%d,gid=%d,umask=0007 i zamontuj go ponownie. Gotowe polecenia są w instrukcji (docs/znajomi.md, Dysk USB).", os.Getuid(), os.Getgid())
	}
	return m + "Na Linuksie wykonaj: sudo chown junkcloud: " + path
}

// device rozpoznaje dysk, na którym leży folder. Zmienna, bo testy mają tylko jeden.
var device = func(path string) (uint64, error) {
	i, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	s, ok := i.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("nieznany dysk")
	}
	return uint64(s.Dev), nil
}

// CheckPath sprawdza folder przed zużyciem jednorazowego zaproszenia.
func CheckPath(path string, quota int64) error {
	if !filepath.IsAbs(path) {
		return errors.New("podaj pełną ścieżkę folderu, np. /mnt/dysk")
	}
	if quota < MinQuota {
		return errors.New("limit miejsca: co najmniej 1 GB")
	}
	f, err := os.CreateTemp(path, ".junk-cloud-test-*")
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("folder " + path + " nie istnieje")
	}
	if err != nil {
		return errors.New(noWrite(path))
	}
	f.Close()
	return os.Remove(f.Name())
}

func Open(dir string, id *cluster.Identity, version string) (*Vault, error) {
	b, err := os.ReadFile(filepath.Join(dir, "guest.json"))
	if err != nil {
		return nil, err
	}
	v := &Vault{Version: version, dir: dir, started: time.Now()}
	if err := json.Unmarshal(b, &v.set); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(filepath.Join(dir, "stats.json")); err == nil {
		json.Unmarshal(b, &v.st)
	}
	if v.st.Days == nil {
		v.st.Days = map[string]Day{}
	}
	if v.st.Since == 0 {
		v.st.Since = time.Now().UnixMilli()
	}
	for _, d := range v.set.disks() {
		x, err := newDrive(d)
		if err != nil {
			return nil, err
		}
		v.drives = append(v.drives, x)
	}
	v.limit()
	v.guest = &cluster.Guest{ID: id, Disk: v,
		Peers: func() []cluster.Peer { return v.settings().Peers },
		Hello: func() cluster.GuestHello { return cluster.GuestHello{Build: v.build(), Leaving: v.settings().Leaving} },
		OnNet: v.onNet}
	return v, nil
}

// Updates włącza zdalne aktualizacje. Wywołać przed Run.
func (v *Vault) Updates(t *update.Target) {
	t.Allow = func() bool { return !v.settings().Manual }
	v.up = t
}

func (v *Vault) build() cluster.Build {
	return cluster.Build{Version: v.Version, Platform: v.up.Platform(), Fault: v.up.Fault()}
}

func (v *Vault) settings() Settings { v.mu.Lock(); defer v.mu.Unlock(); return v.set }

// change zapisuje nowe ustawienia; błąd zapisu zostawia stare.
func (v *Vault) change(f func(*Settings)) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := v.set
	n.More = slices.Clone(n.More)
	f(&n)
	if err := save(filepath.Join(v.dir, "guest.json"), n); err != nil {
		return err
	}
	v.set = n
	v.limit()
	return nil
}

func (v *Vault) limit() {
	switch {
	case v.set.RateBps <= 0:
		v.bps = nil
	case v.bps == nil || int64(v.bps.Limit()) != v.set.RateBps:
		v.bps = rate.NewLimiter(rate.Limit(v.set.RateBps), 256<<10)
	}
}

func (v *Vault) onNet(from string, n cluster.GuestNet) {
	// Dopiero rozmowa z serwerem dowodzi, że nowa wersja działa: skarbiec bez
	// połączenia byłby poza zasięgiem kolejnych poprawek.
	v.healthy.Do(v.up.Healthy)
	s := v.settings()
	p := cluster.MergePeers(s.Peers, n)
	if len(p) == 0 { // wszystkie odłączone: zostaw, znajomy zobaczy błąd połączenia
		return
	}
	a, _ := json.Marshal(p)
	b, _ := json.Marshal(s.Peers)
	if string(a) != string(b) || n.Name != "" && n.Name != s.Name {
		if err := v.change(func(s *Settings) {
			s.Peers = p
			if n.Name != "" {
				s.Name = n.Name
			}
		}); err != nil {
			log.Printf("zapis ustawień: %v", err)
		}
	}
}

// Rejoin przyjmuje nowe zaproszenie, gdy sieć zmieniła serwery albo ten
// komputer był odłączony. Zwykle dysk i dane zostają te same.
func (v *Vault) Rejoin(ctx context.Context, tok string) error {
	v.disks.Lock()
	defer v.disks.Unlock()
	r, err := cluster.JoinGuest(ctx, v.guest.ID, tok)
	if err != nil {
		return err
	}
	s := v.settings()
	_, known := s.disk(r.Provider)
	if known { // główny w sieci może być inny niż tutaj
		r.Provider = s.Provider
	}
	s.Provider, s.Name, s.Peers, s.Leaving = r.Provider, r.Name, r.Peers, false
	if !known {
		if err := prepare(s); err != nil {
			return err
		}
		d, err := newDrive(s.disks()[0])
		if err != nil {
			return err
		}
		d.counted = true
		v.mu.Lock()
		v.drives[0] = d
		v.mu.Unlock()
	}
	return v.change(func(x *Settings) {
		x.Provider, x.Name, x.Peers, x.Leaving = s.Provider, s.Name, s.Peers, false
	})
}

// Run liczy zajęte miejsce, a potem łączy się z siecią do końca ctx.
func (v *Vault) Run(ctx context.Context) {
	v.mu.Lock()
	l := slices.Clone(v.drives)
	v.mu.Unlock()
	var wg sync.WaitGroup
	for _, d := range l {
		wg.Go(func() { v.recount(ctx, d) })
	}
	all := make(chan struct{})
	go func() { wg.Wait(); close(all) }()
	select {
	case <-all:
	case <-ctx.Done():
	case <-time.After(20 * time.Second): // zawieszony albo wielki dysk nie blokuje reszty
	}
	done := make(chan struct{})
	go func() { defer close(done); v.guest.Run(ctx) }()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			v.saveStats()
		case <-ctx.Done():
			<-done
			v.saveStats()
			return
		}
	}
}

func (v *Vault) recount(ctx context.Context, d *drive) {
	var n, b int64
	filepath.WalkDir(filepath.Join(d.path, Root(d.id)), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			if i, err := d.Info(); err == nil {
				n++
				b += i.Size()
			}
		}
		return ctx.Err()
	})
	if ctx.Err() != nil {
		return
	}
	v.mu.Lock()
	d.files, d.used, d.counted = n, b, true
	v.mu.Unlock()
}

func (v *Vault) saveStats() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.dirty {
		return
	}
	old := time.Now().AddDate(0, 0, -30).Format("2006-01-02")
	for d := range v.st.Days {
		if d < old {
			delete(v.st.Days, d)
		}
	}
	if err := save(filepath.Join(v.dir, "stats.json"), v.st); err != nil {
		log.Printf("zapis statystyk: %v", err)
		return
	}
	v.dirty = false
}

// ---- operacje na dysku, tylko dla serwerów sieci (przypięte klucze) ----

var blobName = regexp.MustCompile(`^(data|test|meta)(/[A-Za-z0-9][A-Za-z0-9._-]{0,99}){0,3}$`)

func (v *Vault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/update" && r.Method == http.MethodPost && v.up != nil {
		v.up.ServeHTTP(w, r)
		return
	}
	id, op, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/p/"), "/")
	v.mu.Lock()
	s, ready, bps := v.set, false, v.bps
	var x *drive
	for _, o := range v.drives {
		if o.id == id {
			x, ready = o, o.counted
		}
	}
	v.mu.Unlock()
	if !strings.HasPrefix(r.URL.Path, "/p/") || x == nil {
		http.NotFound(w, r)
		return
	}
	if s.Paused {
		http.Error(w, "skarbiec wstrzymany przez właściciela dysku", http.StatusServiceUnavailable)
		return
	}
	if !ready {
		http.Error(w, "skarbiec liczy pliki po starcie", http.StatusServiceUnavailable)
		return
	}
	d := x.disk
	q := r.URL.Query()
	blob := q.Get("blob")
	if op != "ping" && !blobName.MatchString(blob) {
		http.Error(w, "niedozwolona nazwa", 400)
		return
	}
	ctx := r.Context()
	var err error
	switch op {
	case "put":
		err = v.put(ctx, x, blob, r, bps)
	case "get":
		off, e1 := strconv.ParseInt(q.Get("off"), 10, 64)
		n, e2 := strconv.ParseInt(q.Get("n"), 10, 64)
		if e1 != nil || e2 != nil || off < 0 || n < 0 {
			http.Error(w, "zły zakres", 400)
			return
		}
		var b io.ReadCloser
		if b, err = d.Get(ctx, blob, "", off, n); err == nil {
			defer b.Close()
			v.count(func(t *stats) { t.Reads++ })
			if _, err := io.Copy(w, &flow{v: v, ctx: ctx, r: b, dir: 1, bps: bps}); err != nil {
				panic(http.ErrAbortHandler) // zerwij, żeby ucięcie było widoczne
			}
			return
		}
	case "delete":
		size := x.size(blob)
		if err = d.Delete(ctx, blob, ""); err == nil {
			v.mu.Lock()
			x.used -= size
			x.files--
			v.mu.Unlock()
		}
	case "list":
		var l []string
		if l, err = d.List(ctx, blob); err == nil {
			json.NewEncoder(w).Encode(l)
			return
		}
	case "ping":
		var u provider.Usage
		if u, err = d.Ping(ctx); err == nil {
			err = v.probe(ctx, x)
		}
		if err == nil {
			v.mu.Lock()
			// Tyle, ile naprawdę da się jeszcze zapisać: limit albo wolne miejsce.
			free := max(0, u.Limit-u.Used-1<<30)
			u = provider.Usage{Used: x.used, Limit: min(v.quota(x), x.used+free)}
			v.mu.Unlock()
			v.fault(x, nil)
			json.NewEncoder(w).Encode(u)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	switch {
	case err == nil:
	case errors.Is(err, provider.ErrNotExist):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, provider.ErrFull):
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
	default:
		if ctx.Err() == nil {
			v.fault(x, err)
		}
		http.Error(w, reason(err), http.StatusBadGateway) // ścieżki zostają u znajomego
	}
}

// probe sprawdza zapis po starcie i po nieudanym zapisie. Dysk, który daje się
// tylko czytać, ma być widoczny jako niedziałający, a nie raz tak, raz tak.
func (v *Vault) probe(ctx context.Context, x *drive) error {
	v.mu.Lock()
	need, d := x.broken, x.disk
	v.mu.Unlock()
	if !need {
		return nil
	}
	const blob = "data/zapis" // tam, gdzie leżą kawałki
	_, err := d.Put(ctx, blob, 2, func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("ok")), nil })
	if err != nil && !errors.Is(err, provider.ErrFull) { // pełny dysk nadal oddaje pliki
		return err
	}
	if err == nil {
		d.Delete(ctx, blob, "")
	}
	v.mu.Lock()
	x.broken = false
	v.mu.Unlock()
	return nil
}

// reason mówi właścicielowi sieci, co się stało, bez ścieżek z komputera znajomego.
func reason(err error) string {
	var n syscall.Errno
	switch {
	case errors.Is(err, syscall.EROFS):
		return "dysk znajomego: system pozwala tylko na odczyt folderu"
	case errors.Is(err, fs.ErrPermission):
		return "dysk znajomego: program nie ma prawa pisać w folderze"
	case errors.Is(err, syscall.EIO):
		return "dysk znajomego: błąd sprzętu przy zapisie lub odczycie"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "przerwane przesyłanie"
	case errors.As(err, &n):
		return "dysk znajomego: " + n.Error()
	}
	return "dysk znajomego nie działa; powód jest w jego panelu"
}

// quota to limit dysku; wołać z v.mu. Dysk w trakcie dodawania ma jeszcze zero.
func (v *Vault) quota(x *drive) int64 {
	d, _ := v.set.disk(x.id)
	return d.Quota
}

func (x *drive) size(blob string) int64 {
	if st, err := os.Lstat(filepath.Join(x.path, Root(x.id), blob)); err == nil && st.Mode().IsRegular() {
		return st.Size()
	}
	return 0
}

func (v *Vault) put(ctx context.Context, x *drive, blob string, r *http.Request, bps *rate.Limiter) error {
	n := r.ContentLength
	if n < 0 || n > maxBlob || strings.Count(blob, "/") == 0 {
		return errors.New("zły rozmiar albo nazwa")
	}
	v.mu.Lock()
	if x.used+n > v.quota(x) {
		v.mu.Unlock()
		return provider.ErrFull
	}
	x.used += n // rezerwacja: równoległe zapisy nie przekroczą limitu
	x.files++
	v.mu.Unlock()
	path := filepath.Join(x.path, Root(x.id), blob)
	_, had := os.Lstat(path)
	old := x.size(blob)
	_, err := x.disk.Put(ctx, blob, n, func() (io.ReadCloser, error) {
		return io.NopCloser(&flow{v: v, ctx: ctx, r: r.Body, dir: 0, bps: bps}), nil
	})
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case err != nil:
		if ctx.Err() == nil && !errors.Is(err, provider.ErrFull) && !errors.Is(err, io.ErrUnexpectedEOF) {
			x.broken = true
		}
		x.used -= n
		x.files--
	default:
		if had == nil { // nadpisany
			x.used -= old
			x.files--
		}
		v.st.Writes++
	}
	return err
}

func (v *Vault) fault(x *drive, err error) {
	m := ""
	switch {
	case err == nil:
	case errors.Is(err, syscall.EROFS):
		m = err.Error() + " (system pozwala tylko na odczyt; sprawdź, jak dysk jest zamontowany)"
	case errors.Is(err, fs.ErrPermission) && ownerless(x.path):
		m = noWrite(x.path)
	case errors.Is(err, fs.ErrPermission):
		m = err.Error() + " (na Linuksie: sudo chown -R junkcloud: " + filepath.Join(x.path, "junk-cloud-skarbiec") + ")"
	default:
		m = err.Error()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if x.lastErr != m && m != "" {
		log.Print("dysk: ", m)
	}
	x.lastErr = m
}

func (v *Vault) count(f func(*stats)) { v.mu.Lock(); f(&v.st); v.dirty = true; v.mu.Unlock() }

// flow liczy i ogranicza strumień.
type flow struct {
	v   *Vault
	ctx context.Context
	r   io.Reader
	dir int // 0 = przyjmowane, 1 = oddawane
	bps *rate.Limiter
}

func (f *flow) Read(b []byte) (int, error) {
	if f.bps != nil && len(b) > f.bps.Burst() {
		b = b[:f.bps.Burst()]
	}
	n, err := f.r.Read(b)
	if n > 0 {
		f.v.moved(f.dir, int64(n))
		if f.bps != nil {
			if e := f.bps.WaitN(f.ctx, n); e != nil {
				return n, e
			}
		}
	}
	return n, err
}

func (v *Vault) moved(dir int, n int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	k := now.Format("2006-01-02")
	d := v.st.Days[k]
	if dir == 0 {
		v.st.In += n
		d.In += n
	} else {
		v.st.Out += n
		d.Out += n
	}
	v.st.Days[k] = d
	v.speed[dir].add(now, n)
	v.last, v.dirty = now, true
}

// meter: średnia prędkość z ostatnich 5 pełnych sekund.
type meter struct {
	sec [6]int64
	n   [6]int64
}

func (m *meter) add(t time.Time, n int64) {
	s := t.Unix()
	i := s % 6
	if m.sec[i] != s {
		m.sec[i], m.n[i] = s, 0
	}
	m.n[i] += n
}

func (m *meter) rate(t time.Time) (o int64) {
	for i, s := range m.sec {
		if d := t.Unix() - s; d > 0 && d <= 5 {
			o += m.n[i]
		}
	}
	return o / 5
}
