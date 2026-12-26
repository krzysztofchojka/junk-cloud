// Package provider to sterowniki miejsc na dane.
package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

var (
	ErrNotExist = errors.New("brak pliku u providera")
	ErrOffline  = errors.New("provider offline")
	ErrFull     = errors.New("limit providera wyczerpany")
)

type Usage struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"` // 0 = nieznany
}

// Body otwiera treść od początku, żeby dało się ponowić wysyłkę.
type Body func() (io.ReadCloser, error)

// Driver działa na nazwach względnych wobec folderu junk-cloud, np. data/ab/x.
type Driver interface {
	Put(ctx context.Context, blob string, size int64, body Body) (rid string, err error)
	Get(ctx context.Context, blob, rid string, off, n int64) (io.ReadCloser, error)
	Delete(ctx context.Context, blob, rid string) error
	List(ctx context.Context, dir string) ([]string, error)
	Ping(ctx context.Context) (Usage, error)
}

// Methoder pokazuje w panelu pomiary metod dostępu.
type Methoder interface{ Methods() []MethodStat }

// Limits z ustawień providera.
type Limits struct {
	RateBps  int64
	RPM      int
	Parallel int
}

// Health to stan mierzony przez ten node.
type Health struct {
	State     string       `json:"state"` // online | slow | offline
	LatencyMs int64        `json:"latency_ms"`
	UpBps     int64        `json:"up_bps"`
	DownBps   int64        `json:"down_bps"`
	Fails     int          `json:"fails"`
	LastErr   string       `json:"last_err,omitempty"`
	Since     time.Time    `json:"since"`
	Usage     Usage        `json:"usage"`
	Methods   []MethodStat `json:"methods,omitempty"`
}

// Managed dokłada do sterownika limity, pomiary i wykrywanie awarii.
type Managed struct {
	D       Driver
	ID      string
	OnState func(old, new, err string)
	OnBytes func(up, down int64)

	lim      Limits
	put, get chan struct{}
	bps      *rate.Limiter
	rpm      *rate.Limiter
	mu       sync.Mutex
	h        Health
	up, down speed
}

func Manage(id string, d Driver, l Limits) *Managed {
	if l.Parallel <= 0 {
		l.Parallel = 8
	}
	m := &Managed{D: d, ID: id, lim: l, put: make(chan struct{}, l.Parallel), get: make(chan struct{}, l.Parallel), h: Health{State: "online", Since: time.Now()}}
	if l.RateBps > 0 {
		m.bps = rate.NewLimiter(rate.Limit(l.RateBps), 256<<10)
	}
	if l.RPM > 0 {
		m.rpm = rate.NewLimiter(rate.Limit(float64(l.RPM)/60), max(1, l.RPM/10))
	}
	return m
}

// Share dzieli limity prędkości i zapytań na n node'ów.
func (m *Managed) Share(n int) {
	n = max(1, n)
	if m.bps != nil {
		m.bps.SetLimit(rate.Limit(float64(m.lim.RateBps) / float64(n)))
	}
	if m.rpm != nil {
		m.rpm.SetLimit(rate.Limit(float64(m.lim.RPM) / 60 / float64(n)))
	}
}

func (m *Managed) Health() Health {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.h
	h.UpBps, h.DownBps = m.up.bps, m.down.bps
	if x, ok := m.D.(Methoder); ok {
		h.Methods = x.Methods()
	}
	return h
}

// DownSpeed szacuje prędkość odczytu. Stary pomiar stopniowo traci wagę, żeby
// dysk, który kiedyś zamulił, dostał kolejną szansę. 0 = nie wiadomo.
func (m *Managed) DownSpeed() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return float64(m.down.bps) * (1 + time.Since(m.down.at).Minutes()/15)
}

// UpSpeed to świeży (do 10 minut) pomiar wysyłania; 0 = nie wiadomo.
func (m *Managed) UpSpeed() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.up.at) > 10*time.Minute {
		return 0
	}
	return m.up.bps
}

// Lag odnotowuje odczyt przerwany, bo inny dysk jest szybszy: n bajtów w czasie
// d. Obowiązuje od razu, bez wygładzania, żeby następny kawałek nie zaczynał
// znów od zamulonego dysku. Nie zeruje licznika błędów, bo to nie sukces.
func (m *Managed) Lag(n int64, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n == 0 {
		m.h.LatencyMs = max(m.h.LatencyMs, d.Milliseconds())
		return
	}
	m.down = speed{max(1, int64(float64(n)/d.Seconds())), time.Now()}
}

func (m *Managed) Online() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.h.State != "offline" }

// ewma wygładza pomiar. Przy zmianie ponad 4x średnia geometryczna dogania
// rzeczywistość po 2-3 pomiarach: dysk, który nagle zamulił, nie może długo
// żyć dawną sławą.
func ewma(old, v int64) int64 {
	if old <= 0 || v <= 0 {
		return max(old, v)
	}
	if v > 4*old || old > 4*v {
		return int64(math.Sqrt(float64(old) * float64(v)))
	}
	return (old*7 + v*3) / 10
}

// speed to wygładzona prędkość jednego połączenia i czas ostatniego pomiaru.
type speed struct {
	bps int64
	at  time.Time
}

func (s *speed) add(n int64, d time.Duration) {
	if d <= 0 || (n < 256<<10 && (n == 0 || d < 2*time.Second)) {
		return // zbyt mało danych, żeby to coś mówiło o prędkości
	}
	s.bps, s.at = ewma(s.bps, max(1, int64(float64(n)/d.Seconds()))), time.Now()
}

func (m *Managed) done(err error, lat time.Duration) {
	m.mu.Lock()
	old := m.h.State
	switch {
	case err == nil || errors.Is(err, ErrNotExist):
		m.h.Fails, m.h.LastErr = 0, ""
		if lat > 0 {
			m.h.LatencyMs = ewma(m.h.LatencyMs, max(1, lat.Milliseconds()))
		}
		m.h.State = "online"
		if m.h.LatencyMs > 3000 {
			m.h.State = "slow"
		}
	case errors.Is(err, context.Canceled) || errors.Is(err, ErrFull):
	default:
		m.h.Fails++
		m.h.LastErr = err.Error()
		if m.h.Fails >= 3 {
			m.h.State = "offline"
		}
	}
	cur, msg := m.h.State, m.h.LastErr
	if cur != old {
		m.h.Since = time.Now()
	}
	m.mu.Unlock()
	if cur != old && m.OnState != nil {
		m.OnState(old, cur, msg)
	}
}

func (m *Managed) enter(ctx context.Context, sem chan struct{}) error {
	if m.rpm != nil {
		if err := m.rpm.Wait(ctx); err != nil {
			return err
		}
	}
	if sem == nil {
		return nil
	}
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

const (
	queueWait = 20 * time.Minute // potem kopią zajmie się naprawa
	putStall  = 5 * time.Minute
)

var errStall = errors.New("wysyłanie stanęło")

// progress odsuwa strażnika przy każdym odczycie: wysyłka może trwać długo,
// byle szła do przodu.
type progress struct {
	io.ReadCloser
	w *time.Timer
}

func (p *progress) Read(b []byte) (int, error) {
	n, err := p.ReadCloser.Read(b)
	p.w.Reset(putStall)
	return n, err
}

func (m *Managed) Put(ctx context.Context, blob string, size int64, body Body) (string, error) {
	if !m.Online() {
		return "", ErrOffline
	}
	q, stop := context.WithTimeout(ctx, queueWait)
	err := m.enter(q, m.put)
	stop()
	if err != nil {
		return "", err
	}
	defer func() { <-m.put }()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	w := time.AfterFunc(putStall, func() { cancel(errStall) })
	defer w.Stop()
	t := time.Now()
	var ours error // błąd naszego źródła nie obciąża providera
	rid, err := m.D.Put(ctx, blob, size, func() (io.ReadCloser, error) {
		w.Stop() // pobieranie z innego dysku ma własny limit
		r, err := body()
		w.Reset(putStall)
		if err != nil {
			ours = err
			return nil, err
		}
		t = time.Now() // czas zdobycia danych to nie wina tego dysku
		r = &progress{r, w}
		if m.bps == nil {
			return r, nil
		}
		return &limited{r, ctx, m.bps}, nil
	})
	if ours != nil && err != nil {
		return "", fmt.Errorf("źródło: %w", ours)
	}
	if err != nil && context.Cause(ctx) == errStall {
		err = errStall
	}
	m.done(err, 0)
	if err != nil {
		return "", fmt.Errorf("zapis: %w", err)
	}
	m.mu.Lock()
	m.up.add(size, time.Since(t))
	m.mu.Unlock()
	if m.OnBytes != nil {
		m.OnBytes(size, 0)
	}
	return rid, nil
}

// Get działa też, gdy provider jest oznaczony offline: przy odczycie lepiej spróbować.
func (m *Managed) Get(ctx context.Context, blob, rid string, off, n int64) (io.ReadCloser, error) {
	if err := m.enter(ctx, m.get); err != nil {
		return nil, err
	}
	t := time.Now()
	r, err := m.D.Get(ctx, blob, rid, off, n)
	m.done(err, time.Since(t))
	if err != nil {
		<-m.get
		return nil, fmt.Errorf("odczyt: %w", err)
	}
	if m.bps != nil {
		r = &limited{r, ctx, m.bps}
	}
	return &counted{ReadCloser: r, m: m, t: t}, nil
}

func (m *Managed) Delete(ctx context.Context, blob, rid string) error {
	if err := m.enter(ctx, nil); err != nil {
		return err
	}
	err := m.D.Delete(ctx, blob, rid)
	if errors.Is(err, ErrNotExist) {
		err = nil
	}
	m.done(err, 0)
	return err
}

func (m *Managed) List(ctx context.Context, dir string) ([]string, error) {
	if err := m.enter(ctx, nil); err != nil {
		return nil, err
	}
	return m.D.List(ctx, dir)
}

func (m *Managed) Ping(ctx context.Context) error {
	if err := m.enter(ctx, nil); err != nil {
		return err
	}
	t := time.Now()
	u, err := m.D.Ping(ctx)
	m.done(err, time.Since(t))
	if err == nil {
		m.mu.Lock()
		m.h.Usage = u
		m.mu.Unlock()
	}
	return err
}

type limited struct {
	io.ReadCloser
	ctx context.Context
	l   *rate.Limiter
}

func (l *limited) Read(p []byte) (int, error) {
	if len(p) > 64<<10 {
		p = p[:64<<10]
	}
	n, err := l.ReadCloser.Read(p)
	if n > 0 {
		if e := l.l.WaitN(l.ctx, n); e != nil {
			return n, e
		}
	}
	return n, err
}

type counted struct {
	io.ReadCloser
	m    *Managed
	t    time.Time
	n    int64
	once sync.Once
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n += int64(n)
	if err != nil && err != io.EOF {
		c.m.done(err, 0)
	}
	return n, err
}

func (c *counted) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(func() {
		<-c.m.get
		c.m.mu.Lock()
		c.m.down.add(c.n, time.Since(c.t))
		c.m.mu.Unlock()
		if c.m.OnBytes != nil {
			c.m.OnBytes(0, c.n)
		}
	})
	return err
}

// New buduje sterownik z parametrów; secret jest już odszyfrowany.
func New(typ, id, root string, p, secret map[string]string) (Driver, error) {
	switch typ {
	case "local":
		return newLocal(id, p["path"], root, p["reserve"])
	case "s3":
		return newS3(root, p, secret)
	case "filejump":
		return newFileJump(root, p, secret)
	case "bunny":
		return newBunny(root, p, secret)
	case "ftp", "sftp", "smb":
		return newRemote(typ, root, p, secret)
	}
	return nil, fmt.Errorf("nieznany typ providera %q", typ)
}
