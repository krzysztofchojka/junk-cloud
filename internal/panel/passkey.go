package panel

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"junkcloud/internal/crypt"
	"junkcloud/internal/guard"
	"junkcloud/internal/store"
)

// Passkey zastępuje hasło i kod 2FA: urządzenie samo sprawdza odcisk palca
// lub PIN, więc wymagamy weryfikacji użytkownika.

// ceremony to rozpoczęta rejestracja lub logowanie; klucz mapy to challenge.
type ceremony struct {
	user string // "" = logowanie
	name string
	rp   string
	data webauthn.SessionData
	exp  time.Time
}

type waUser struct {
	u  *store.User
	rp string
}

// userHandle nie zdradza nazwy konta urządzeniu ani przeglądarce.
func userHandle(name string) []byte {
	h := sha256.Sum256([]byte("junk-cloud/passkey/" + name))
	return h[:]
}

func (w waUser) WebAuthnID() []byte          { return userHandle(w.u.Name) }
func (w waUser) WebAuthnName() string        { return w.u.Name }
func (w waUser) WebAuthnDisplayName() string { return w.u.Name }
func (w waUser) WebAuthnCredentials() (o []webauthn.Credential) {
	for _, k := range w.u.Passkeys {
		var c webauthn.Credential
		if k.RP == w.rp && json.Unmarshal(k.Cred, &c) == nil {
			o = append(o, c)
		}
	}
	return
}

var errNoPasskey = bad("Passkey działa tylko, gdy panel jest otwarty przez https:// i domenę.")

// origin sprawdza, skąd przyszło zapytanie. Zwraca domenę i pełny origin.
func (p *Panel) origin(r *http.Request) (string, string, error) {
	u, err := url.Parse(r.Header.Get("Origin"))
	if err != nil {
		return "", "", errNoPasskey
	}
	h := strings.ToLower(u.Hostname())
	if s := p.Cfg.Panel.Site; s != "" && r.Header.Get("Origin") == s {
		return h, s, nil // wspólna strona pyta serwer pod innym adresem
	}
	if h != reqHost(r) || net.ParseIP(h) != nil || u.Scheme != "https" && h != "localhost" || !strings.Contains(h, ".") && h != "localhost" {
		return "", "", errNoPasskey
	}
	return h, u.Scheme + "://" + u.Host, nil
}

func under(host, rp string) bool { return host == rp || strings.HasSuffix(host, "."+rp) }

// rps zwraca domeny passkeyów, których można użyć na tym hoście.
func (p *Panel) rps(host string) []string {
	us, _ := store.All[store.User](p.S, store.KUser)
	var o []string
	for _, u := range us {
		for _, k := range u.Passkeys {
			if !u.Disabled && under(host, k.RP) && !slices.Contains(o, k.RP) {
				o = append(o, k.RP)
			}
		}
	}
	slices.SortFunc(o, func(a, b string) int { return len(a) - len(b) })
	return o
}

// newRP wybiera domenę nowego passkeya: najkrótszą z naszych nadrzędnych, żeby
// jeden odcisk działał w panelach wszystkich serwerów pod tą domeną.
func (p *Panel) newRP(host string) string {
	rp := host
	try := append(p.rps(host), p.siteHost())
	as, _ := store.All[store.Addr](p.S, store.KAddr)
	for _, a := range as {
		try = append(try, a.Domain)
		if u, err := url.Parse(a.Panel); err == nil {
			try = append(try, strings.ToLower(u.Hostname()))
		}
	}
	for _, x := range try {
		if strings.Contains(x, ".") && under(host, x) && len(x) < len(rp) {
			rp = x
		}
	}
	return rp
}

func relying(rp, orig string) (*webauthn.WebAuthn, error) {
	return webauthn.New(&webauthn.Config{RPID: rp, RPDisplayName: "junk-cloud", RPOrigins: []string{orig},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{ResidentKey: protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired}})
}

func (p *Panel) begin(c ceremony) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for k, x := range p.passkeys {
		if now.After(x.exp) || len(p.passkeys) > 5000 {
			delete(p.passkeys, k)
		}
	}
	c.exp = now.Add(3 * time.Minute)
	p.passkeys[c.data.Challenge] = c
}

// take oddaje ceremonię tylko raz, więc odpowiedzi nie da się powtórzyć.
func (p *Panel) take(challenge, user string) (ceremony, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.passkeys[challenge]
	if !ok || c.user != user || time.Now().After(c.exp) {
		return c, bad("Minął czas na potwierdzenie. Spróbuj jeszcze raz.")
	}
	delete(p.passkeys, challenge)
	return c, nil
}

func (p *Panel) passkeyStart(r *http.Request, u *store.User, name string) (any, error) {
	host, orig, err := p.origin(r)
	if err != nil {
		return nil, err
	}
	if len(u.Passkeys) >= 20 {
		return nil, bad("Masz już 20 passkeyów. Usuń któryś.")
	}
	rp := p.newRP(host)
	wa, err := relying(rp, orig)
	if err != nil {
		return nil, err
	}
	w := waUser{u, rp}
	var ex []protocol.CredentialDescriptor
	for _, c := range w.WebAuthnCredentials() {
		ex = append(ex, c.Descriptor())
	}
	o, s, err := wa.BeginRegistration(w, webauthn.WithExclusions(ex))
	if err != nil {
		return nil, err
	}
	p.begin(ceremony{user: u.Name, name: name, rp: rp, data: *s})
	return o, nil
}

type passkeyReply struct {
	Challenge string
	Cred      json.RawMessage
}

func (p *Panel) passkeyAdd(r *http.Request, u *store.User, in passkeyReply) (any, error) {
	c, err := p.take(in.Challenge, u.Name)
	if err != nil {
		return nil, err
	}
	_, orig, err := p.origin(r)
	if err != nil {
		return nil, err
	}
	wa, err := relying(c.rp, orig)
	if err != nil {
		return nil, err
	}
	x, err := protocol.ParseCredentialCreationResponseBody(bytes.NewReader(in.Cred))
	if err != nil {
		return nil, bad("Przeglądarka zwróciła nieprawidłowy passkey.")
	}
	cr, err := wa.CreateCredential(waUser{u, c.rp}, c.data, x)
	if err != nil {
		return nil, bad("Passkey odrzucony: " + err.Error())
	}
	b, err := json.Marshal(cr)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(c.name)
	if name == "" {
		name = "passkey"
	}
	if q := []rune(name); len(q) > 40 {
		name = string(q[:40])
	}
	u.Passkeys = append(u.Passkeys, store.Passkey{ID: crypt.ID()[:12], Name: name, RP: c.rp, Created: time.Now().UnixMilli(), Cred: b})
	p.S.Event("warn", "logowanie", "%s dodał(a) passkey %s", u.Name, name)
	return nil, p.S.Put(store.Write{Kind: store.KUser, Key: u.Name, Doc: u})
}

func (p *Panel) passkeyLoginStart(r *http.Request) (any, error) {
	if err := p.guard.Check(ipKey(r)); err != nil {
		return nil, err
	}
	host, orig, err := p.origin(r)
	if err != nil {
		return nil, err
	}
	l := p.rps(host)
	if len(l) == 0 {
		return nil, bad("Dla tej domeny nie ma jeszcze passkeya. Zaloguj się hasłem i dodaj go w zakładce Dostęp.")
	}
	wa, err := relying(l[0], orig)
	if err != nil {
		return nil, err
	}
	o, s, err := wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, err
	}
	p.begin(ceremony{rp: l[0], data: *s})
	return o, nil
}

func (p *Panel) passkeyLogin(w http.ResponseWriter, r *http.Request, in passkeyReply) (any, error) {
	ip := ipKey(r)
	if err := p.guard.Check(ip); err != nil {
		return nil, err
	}
	c, err := p.take(in.Challenge, "")
	if err != nil {
		return nil, err
	}
	u, err := func() (*store.User, error) {
		_, orig, err := p.origin(r)
		if err != nil {
			return nil, err
		}
		wa, err := relying(c.rp, orig)
		if err != nil {
			return nil, err
		}
		x, err := protocol.ParseCredentialRequestResponseBody(bytes.NewReader(in.Cred))
		if err != nil {
			return nil, err
		}
		var u *store.User
		_, cr, err := wa.ValidatePasskeyLogin(func(_, handle []byte) (webauthn.User, error) {
			us, err := store.All[store.User](p.S, store.KUser)
			for _, y := range us {
				if !y.Disabled && bytes.Equal(userHandle(y.Name), handle) {
					u = &y
					return waUser{u, c.rp}, nil
				}
			}
			return nil, errors.Join(err, errors.New("nieznane konto"))
		}, c.data, x)
		if err != nil {
			return nil, err
		}
		// Licznik mają tylko klucze sprzętowe; cofnięty oznacza kopię klucza.
		if cr.Authenticator.CloneWarning {
			return nil, errors.New("licznik klucza się cofnął")
		}
		if cr.Authenticator.SignCount > 0 {
			for i, k := range u.Passkeys {
				var old webauthn.Credential
				if json.Unmarshal(k.Cred, &old) == nil && bytes.Equal(old.ID, cr.ID) {
					if u.Passkeys[i].Cred, err = json.Marshal(cr); err != nil {
						return nil, err
					}
				}
			}
			return u, p.S.Put(store.Write{Kind: store.KUser, Key: u.Name, Doc: u})
		}
		return u, nil
	}()
	if err != nil {
		p.failedIP(r)
		p.S.Event("warn", "logowanie", "odrzucony passkey z %s: %v", clientIP(r), err)
		return nil, httpErr{401, "Ten passkey nie pasuje do żadnego konta."}
	}
	p.guard.OK(ip)
	p.guard.Trust(u.Name, ip)
	return p.open(w, r, u, "passkeyem")
}

type passkeyOut struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	RP      string `json:"rp"`
	Created int64  `json:"created"`
}

func passkeyList(u *store.User) []passkeyOut {
	o := []passkeyOut{}
	for _, k := range u.Passkeys {
		o = append(o, passkeyOut{k.ID, k.Name, k.RP, k.Created})
	}
	return o
}

// confirm2 potwierdza tożsamość obecnym hasłem albo, przy włączonym 2FA, kodem.
func (p *Panel) confirm2(u *store.User, v string) error {
	v = strings.TrimSpace(v)
	if len(u.TOTP) == 0 || len(v) != 6 || strings.Trim(v, "0123456789") != "" {
		return p.confirm(u, v)
	}
	if err := p.guard.Check("c/" + u.Name); err != nil {
		return err
	}
	var sec []byte
	if err := p.E.Unseal(u.TOTP, "totp/"+u.Name, &sec); err != nil {
		return err
	}
	if !p.checkTOTP(u.Name, sec, v) {
		p.guard.Fail("c/"+u.Name, guard.PerIP)
		return httpErr{403, "Zły kod 2FA albo użyty przed chwilą. Poczekaj na następny."}
	}
	return nil
}
