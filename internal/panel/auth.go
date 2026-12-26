package panel

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"junkcloud/internal/cluster"
	"junkcloud/internal/crypt"
	"junkcloud/internal/guard"
	"junkcloud/internal/store"
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func totp(secret []byte, step int64) string {
	var m [8]byte
	binary.BigEndian.PutUint64(m[:], uint64(step))
	h := hmac.New(sha1.New, secret)
	h.Write(m[:])
	s := h.Sum(nil)
	o := s[19] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(s[o:])&0x7fffffff)%1000000)
}

// checkTOTP dopuszcza sąsiednie okna i blokuje ponowne użycie kodu.
func (p *Panel) checkTOTP(user string, secret []byte, code string) bool {
	now := time.Now().Unix() / 30
	p.mu.Lock()
	defer p.mu.Unlock()
	for s := now - 1; s <= now+1; s++ {
		if s > p.usedStep[user] && subtle.ConstantTimeCompare([]byte(totp(secret, s)), []byte(code)) == 1 {
			p.usedStep[user] = s
			return true
		}
	}
	return false
}

func SetPassword(u *store.User, pass string) error {
	if len(pass) < 10 {
		return errors.New("hasło musi mieć co najmniej 10 znaków")
	}
	u.Salt = crypt.Random(16)
	u.Hash = crypt.PassKey(pass, u.Salt)
	return nil
}

func passOK(u *store.User, pass string) bool {
	return subtle.ConstantTimeCompare(crypt.PassKey(pass, u.Salt), u.Hash) == 1
}

// session leży we wspólnej bazie, więc po awarii jednego serwera strona
// przechodzi na inny bez ponownego logowania. Kluczem jest skrót ciasteczka:
// z bazy ani z jej kopii nie da się odtworzyć sesji. Odcisk hasła sprawia, że
// jego zmiana na dowolnym serwerze kończy sesje na wszystkich.
type session struct {
	User string `json:"u"`
	Pass string `json:"p"`
	Exp  int64  `json:"e"` // ms
}

const sessionFor = 12 * time.Hour

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func passMark(u *store.User) string { return hash("jc-session/" + string(u.Hash)) }

// cookies zwraca wszystkie wartości: ciasteczko domeny i ciasteczko samego
// hosta mogą przyjść razem.
func cookies(r *http.Request) (o []string) {
	for _, c := range r.CookiesNamed("jc") {
		if c.Value != "" {
			o = append(o, c.Value)
		}
	}
	return
}

// cookie ustawia sesję. Pod wspólną stroną ciasteczko obejmuje całą jej
// domenę, żeby działało na każdym serwerze w jej poddomenach.
func (p *Panel) cookie(w http.ResponseWriter, r *http.Request, v string, age int) {
	c := http.Cookie{Name: "jc", Value: v, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: age,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" || strings.HasPrefix(r.Header.Get("Origin"), "https://")}
	if d := p.siteHost(); d != "" && under(reqHost(r), d) {
		c.Domain = d
	}
	http.SetCookie(w, &c)
}

// siteHost to domena wspólnej strony panelu albo "".
func (p *Panel) siteHost() string {
	u, _ := url.Parse(p.Cfg.Panel.Site)
	if u == nil {
		return ""
	}
	return u.Hostname()
}

func reqHost(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		h = r.Host
	}
	return strings.ToLower(h)
}

func recHash(c string) string {
	h := sha256.Sum256([]byte(strings.ToLower(strings.ReplaceAll(strings.TrimSpace(c), "-", ""))))
	return hex.EncodeToString(h[:])
}

func clientIP(r *http.Request) string { return guard.ClientIP(r) }

func ipKey(r *http.Request) string { return guard.Net(clientIP(r)) }

// failedIP liczy błąd adresowi i zapisuje w dzienniku początek blokady.
func (p *Panel) failedIP(r *http.Request) {
	if p.guard.Fail(ipKey(r), guard.PerIP) {
		p.S.Event("warn", "logowanie", "za dużo nieudanych prób z %s, kolejne z coraz dłuższą przerwą", clientIP(r))
	}
}

type creds struct{ User, Pass, Code string }

var needCode = map[string]bool{"need_code": true}

// verify sprawdza hasło i 2FA. Zwraca nil bez błędu, gdy brakuje tylko kodu.
func (p *Panel) verify(r *http.Request, in creds) (*store.User, error) {
	ip := ipKey(r)
	acc, code := "u/"+in.User, "t/"+in.User
	keys := []string{ip, code}
	// Przerwa na konto omija adresy, z których właściciel już się logował,
	// żeby obcy nie mógł go odciąć.
	if !p.guard.Trusted(in.User, ip) {
		keys = append(keys, acc)
	}
	if err := p.guard.Check(keys...); err != nil {
		return nil, err
	}
	bad := func(k string, rule guard.Rule) (*store.User, error) {
		p.S.Event("warn", "logowanie", "nieudane logowanie z %s", clientIP(r))
		p.failedIP(r)
		if p.guard.Fail(k, rule) {
			p.S.Event("warn", "logowanie", "za dużo nieudanych prób na konto %.40q, kolejne z coraz dłuższą przerwą", in.User)
		}
		return nil, httpErr{401, "Zły login, hasło lub kod."}
	}
	var u store.User
	p.argon <- struct{}{}                          // Argon2 zużywa 64 MiB, więc najwyżej 2 naraz
	if err := p.guard.Check(keys...); err != nil { // blokada mogła przyjść w kolejce
		<-p.argon
		return nil, err
	}
	ok := false
	if p.S.Get(store.KUser, in.User, &u) == nil {
		ok = passOK(&u, in.Pass)
	} else {
		crypt.PassKey(in.Pass, make([]byte, 16)) // ten sam czas dla nieistniejącego konta
	}
	if !ok || u.Disabled {
		// Błąd liczy się, zanim ruszy następny z kolejki.
		defer func() { <-p.argon }()
		return bad(acc, guard.PerAccount)
	}
	<-p.argon
	if len(u.TOTP) > 0 {
		if in.Code == "" {
			return nil, nil
		}
		var sec []byte
		if err := p.E.Unseal(u.TOTP, "totp/"+u.Name, &sec); err != nil {
			return nil, err
		}
		if !p.checkTOTP(u.Name, sec, strings.TrimSpace(in.Code)) {
			i := -1
			for j, h := range u.Recovery {
				if h == recHash(in.Code) {
					i = j
				}
			}
			if i < 0 {
				// Tu dochodzi tylko ktoś, kto zna hasło, więc przerwy mogą być długie.
				return bad(code, guard.PerIP)
			}
			used := u.Recovery[i]
			fresh := false // ten sam kod wysłany dwa razy naraz działa raz
			if err := p.edit(&u, func(x *store.User) {
				n := len(x.Recovery)
				x.Recovery = slices.DeleteFunc(x.Recovery, func(h string) bool { return h == used })
				fresh = len(x.Recovery) < n
			}); err != nil {
				return nil, err
			}
			if !fresh {
				return bad(code, guard.PerIP)
			}
			p.S.Event("warn", "logowanie", "%s użył(a) kodu zapasowego, zostało %d", u.Name, len(u.Recovery))
		}
	}
	p.guard.OK(ip, acc, code)
	p.guard.Trust(u.Name, ip)
	return &u, nil
}

func (p *Panel) login(w http.ResponseWriter, r *http.Request, in creds) (any, error) {
	u, err := p.verify(r, in)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return needCode, nil
	}
	return p.open(w, r, u, "hasłem")
}

func (p *Panel) open(w http.ResponseWriter, r *http.Request, u *store.User, how string) (any, error) {
	out, err := p.start(w, r, u)
	if err == nil {
		p.S.Event("info", "logowanie", "%s zalogowany(-a) %s z %s", u.Name, how, clientIP(r))
	}
	return out, err
}

// start zakłada sesję i ustawia ciasteczko. Przy okazji sprząta wygasłe.
func (p *Panel) start(w http.ResponseWriter, r *http.Request, u *store.User) (any, error) {
	id := crypt.ID() + crypt.ID()
	now := time.Now()
	ws := []store.Write{{Kind: store.KSession, Key: hash(id), Doc: session{u.Name, passMark(u), now.Add(sessionFor).UnixMilli()}}}
	old, err := store.All[session](p.S, store.KSession)
	if err != nil {
		return nil, err
	}
	for k, s := range old {
		if now.UnixMilli() > s.Exp {
			ws = append(ws, store.Write{Kind: store.KSession, Key: k})
		}
	}
	if err := p.S.Put(ws...); err != nil {
		return nil, err
	}
	p.cookie(w, r, id, int(sessionFor.Seconds()))
	return map[string]bool{"ok": true}, nil
}

const noDoor = "Ten serwer nie przyjmuje połączeń innych: nie ma domeny z HTTPS ani adresu sieci. Użyj panelu serwera, który je przyjmuje."

// join wystawia nowemu node'owi jednorazowe zaproszenie po zalogowaniu
// administratora. Zaproszenie daje klucz sieci, więc 2FA jest obowiązkowe.
func (p *Panel) join(w http.ResponseWriter, r *http.Request, in creds) (any, error) {
	addrs := p.inviteAddrs()
	if len(addrs) == 0 {
		return nil, bad(noDoor)
	}
	u, err := p.verify(r, in)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return needCode, nil
	}
	if u.Role != "admin" {
		return nil, httpErr{403, "Serwer może dołączyć tylko administrator."}
	}
	if len(u.TOTP) == 0 {
		return nil, httpErr{403, "Najpierw włącz 2FA na tym koncie (panel → Dostęp) albo użyj tokenu z zakładki Serwery."}
	}
	t, err := p.C.Invite(strings.Join(addrs, ","))
	if err != nil {
		return nil, err
	}
	toks := []string{t}
	for _, a := range addrs { // starsze wersje znają tylko jeden adres w tokenie
		x, err := cluster.ParseToken(t)
		if err != nil {
			return nil, err
		}
		x.Addr = a
		toks = append(toks, x.String())
	}
	p.S.Event("warn", "sieć", "%s dołącza nowy serwer z %s", u.Name, clientIP(r))
	return map[string]any{"tokens": toks, "site": p.Cfg.Panel.Site}, nil
}

func (p *Panel) who(r *http.Request) *store.User {
	for _, c := range cookies(r) {
		var s session
		if p.S.Get(store.KSession, hash(c), &s) != nil || time.Now().UnixMilli() > s.Exp {
			continue
		}
		u := &store.User{}
		if p.S.Get(store.KUser, s.User, u) == nil && !u.Disabled && passMark(u) == s.Pass {
			return u
		}
	}
	return nil
}

// edit zmienia własne konto zalogowanego. Czyta je na nowo tuż przed zapisem,
// żeby stara kopia nie przywróciła roli, limitów ani konta, które administrator
// właśnie zablokował. Znajomy nie zmieni nic, gdy któryś serwer jest odcięty:
// mogła tam czekać decyzja administratora, a jego zapis byłby nowszy.
func (p *Panel) edit(u *store.User, f func(x *store.User)) error {
	p.accounts.Lock()
	defer p.accounts.Unlock()
	var x store.User
	if p.S.Get(store.KUser, u.Name, &x) != nil || x.Disabled || x.Role != u.Role || passMark(&x) != passMark(u) {
		return httpErr{401, "Konto właśnie się zmieniło. Zaloguj się ponownie."}
	}
	if isFriend(&x) && !p.whole() {
		return httpErr{503, "Jeden z serwerów jest niedostępny. Zmień ustawienia konta, gdy wróci."}
	}
	f(&x)
	if err := p.S.Put(store.Write{Kind: store.KUser, Key: x.Name, Doc: x}); err != nil {
		return err
	}
	*u = x
	return nil
}

// whole: widać wszystkie serwery sieci.
func (p *Panel) whole() bool {
	ns, err := store.All[store.Node](p.S, store.KNode)
	on := p.C.Online()
	for id, n := range ns {
		if !n.Revoked && id != p.S.Node && !slices.Contains(on, id) {
			return false
		}
	}
	return err == nil
}

// endSessions wylogowuje konto na wszystkich serwerach.
func (p *Panel) endSessions(user string) error {
	l, err := store.All[session](p.S, store.KSession)
	if err != nil {
		return err
	}
	var ws []store.Write
	for k, s := range l {
		if s.User == user {
			ws = append(ws, store.Write{Kind: store.KSession, Key: k})
		}
	}
	if len(ws) == 0 {
		return nil
	}
	return p.S.Put(ws...)
}

func (p *Panel) totpStart(u *store.User) (any, error) {
	if len(u.TOTP) > 0 {
		return nil, httpErr{400, "2FA jest już włączone."}
	}
	sec := crypt.Random(20)
	p.mu.Lock()
	p.pending[u.Name] = sec
	p.mu.Unlock()
	s := b32.EncodeToString(sec)
	uri := "otpauth://totp/" + url.PathEscape("junk-cloud:"+u.Name) + "?secret=" + s + "&issuer=junk-cloud"
	png, err := qrcode.Encode(uri, qrcode.Medium, 240)
	if err != nil {
		return nil, err
	}
	return map[string]string{"secret": s, "qr": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)}, nil
}

func (p *Panel) totpEnable(u *store.User, code string) (any, error) {
	p.mu.Lock()
	sec := p.pending[u.Name]
	p.mu.Unlock()
	if sec == nil || !p.checkTOTP(u.Name, sec, strings.TrimSpace(code)) {
		return nil, httpErr{400, "Kod się nie zgadza. Sprawdź, czy zegar telefonu jest dobrze ustawiony."}
	}
	var codes, hashes []string
	for range 10 {
		c := strings.ToLower(b32.EncodeToString(crypt.Random(10)))
		c = c[:4] + "-" + c[4:8] + "-" + c[8:12] + "-" + c[12:16]
		codes = append(codes, c)
		hashes = append(hashes, recHash(c))
	}
	p.mu.Lock()
	delete(p.pending, u.Name)
	p.mu.Unlock()
	return map[string]any{"codes": codes}, p.edit(u, func(x *store.User) { x.TOTP, x.Recovery = p.E.Seal(sec, "totp/"+x.Name), hashes })
}
