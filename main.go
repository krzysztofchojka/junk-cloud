// junk-cloud: wiele tanich dysków jako jedna, szyfrowana przestrzeń S3.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"junkcloud/internal/alert"
	"junkcloud/internal/cluster"
	"junkcloud/internal/config"
	"junkcloud/internal/crypt"
	"junkcloud/internal/dav"
	"junkcloud/internal/engine"
	"junkcloud/internal/gate"
	"junkcloud/internal/panel"
	"junkcloud/internal/provider"
	"junkcloud/internal/s3api"
	"junkcloud/internal/smb"
	"junkcloud/internal/store"
	"junkcloud/internal/update"
)

var version = "0.1.0-dev"

const usage = `junk-cloud ` + "%s" + `

  junk-cloud init    -config PLIK -name NAZWA -data FOLDER   nowa sieć, pierwszy node
  junk-cloud join    -config PLIK -name NAZWA -data FOLDER [-listen IP,IP]
                                                             dołącz do sieci: pyta o adres panelu
                                                             i konto albo o token; -listen dodaje
                                                             adresy usług, np. z sieci domowej
  junk-cloud recover -config PLIK -name NAZWA -data FOLDER -kit PLIK
                                                             odtwórz sieć z zestawu ratunkowego
  junk-cloud setup   -config PLIK -data FOLDER               kreator w przeglądarce (uruchamia go install.sh)
  junk-cloud run     -config PLIK                            uruchom node
  junk-cloud passwd  -config PLIK -user KONTO                nowe hasło, bez 2FA i passkeyów (usługa musi stać)
  junk-cloud site    -from ADRES -out FOLDER                 zapisz stronę panelu dla Cloudflare
                                                             (ADRES: S3 dowolnego serwera)
  junk-cloud apply-update                                    zainstaluj paczkę z panelu (robi to systemd)
  junk-cloud version
`

// secrets to plik secret.json: klucz node'a i klucz klastra.
type secrets struct {
	Seed []byte `json:"node_seed"`
	Key  []byte `json:"cluster_key,omitempty"`
	// Guest: ten komputer to skarbiec znajomego, a nie serwer sieci.
	Guest bool `json:"guest,omitempty"`
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		fmt.Printf(usage, version)
		os.Exit(2)
	}
	cmd := os.Args[1]
	fl := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfg := fl.String("config", "/etc/junk-cloud/config.toml", "plik ustawień")
	name := fl.String("name", "", "nazwa node'a")
	data := fl.String("data", "/var/lib/junk-cloud", "folder danych node'a")
	kit := fl.String("kit", "", "zestaw ratunkowy")
	user := fl.String("user", "admin", "konto")
	extra := fl.String("listen", "", "dodatkowe adresy IP usług nowego node'a")
	addr := fl.String("addr", ":7770", "adres kreatora")
	from := fl.String("from", "http://127.0.0.1:7771", "adres S3 działającego serwera")
	out := fl.String("out", "dist/site", "folder na stronę panelu")
	fl.Parse(os.Args[2:])
	var err error
	switch cmd {
	case "init":
		err = create(*cfg, *name, *data, "", nil, nil, func(s *store.Store, id *cluster.Identity) error {
			pass := crypt.ID()[:20]
			u := store.User{Name: "admin", Role: "admin"}
			if err := panel.SetPassword(&u, pass); err != nil {
				return err
			}
			fmt.Printf("\nKonto panelu: admin\nHasło:        %s\nZmień je po pierwszym zalogowaniu i włącz 2FA.\n", pass)
			return s.Put(store.Write{Kind: store.KUser, Key: "admin", Doc: u})
		})
	case "join":
		err = join(*cfg, *name, *data, *extra)
	case "setup":
		err = setup(*cfg, *data, *addr)
	case "recover":
		err = recovery(*cfg, *name, *data, *kit)
	case "run":
		err = run(*cfg)
	case "passwd":
		err = passwd(*cfg, *user)
	case "site":
		err = site(*from, *out)
	case "apply-update":
		err = update.Apply(version)
	case "version":
		fmt.Println(version)
	default:
		fmt.Printf(usage, version)
		os.Exit(2)
	}
	var again restarting
	if errors.As(err, &again) {
		again.exec()
	}
	if err != nil {
		log.Fatal("błąd: ", err)
	}
}

// restarting: program podmienił sam siebie (macOS, bez systemd) i ma ruszyć od
// nowa w tym samym procesie.
type restarting string

func (r restarting) Error() string { return "ponowny start po aktualizacji" }
func (r restarting) exec() {
	log.Print(r.Error())
	log.Fatal("błąd: ", syscall.Exec(string(r), append([]string{string(r)}, os.Args[1:]...), os.Environ()))
}

func ask(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return strings.TrimSpace(string(b)), err
	}
	return line("")
}

var stdin = bufio.NewReader(os.Stdin)

// line czyta jawną odpowiedź, a ask ukrywa pisane znaki.
func line(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	l, err := stdin.ReadString('\n')
	if errors.Is(err, io.EOF) && l != "" {
		err = nil
	}
	return strings.TrimSpace(l), err
}

func dbPath(d string) string { return filepath.Join(d, "junk-cloud.db") }

// create zakłada folder danych, tożsamość i plik ustawień nowego node'a.
func create(cfg, name, data, site string, ips []string, sec *secrets, then func(*store.Store, *cluster.Identity) error) error {
	if name == "" {
		return errors.New("podaj -name")
	}
	data, err := filepath.Abs(data)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(data, "secret.json")); err == nil {
		return fmt.Errorf("w %s jest już node", data)
	}
	if sec == nil {
		sec = &secrets{Seed: cluster.NewKey(), Key: crypt.Random(32)}
	}
	id, err := cluster.LoadIdentity(sec.Seed)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(cfg); errors.Is(err, os.ErrNotExist) {
		if err := config.Write(cfg, name, data, site, ips...); err != nil {
			return err
		}
		fmt.Println("Plik ustawień:", cfg)
	} else if c, err := config.Load(cfg); err != nil {
		return err
	} else if c.Node.DataDir != data || c.Node.Name != name {
		return fmt.Errorf("%s już istnieje i ma inną nazwę lub folder danych", cfg)
	}
	s, err := store.Open(dbPath(data), id.ID)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.Put(store.Write{Kind: store.KNode, Key: id.ID, Doc: store.Node{ID: id.ID, Name: name, Cert: id.FP}}); err != nil {
		return err
	}
	if err := then(s, id); err != nil {
		return err
	}
	b, _ := json.Marshal(sec)
	return os.WriteFile(filepath.Join(data, "secret.json"), b, 0o600)
}

func recovery(cfg, name, data, kitPath string) error {
	b, err := os.ReadFile(kitPath)
	if err != nil {
		return err
	}
	pass, err := ask("Hasło zestawu ratunkowego: ")
	if err != nil {
		return err
	}
	k, err := panel.OpenKit(b, pass)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dbPath(data)); err == nil {
		return fmt.Errorf("w %s jest już baza", data)
	}
	ctx, f := context.WithTimeout(context.Background(), 10*time.Minute)
	defer f()
	e := engine.New(nil, nil, k.Key)
	var best provider.Driver
	latest := ""
	for _, p := range k.Providers {
		sec := map[string]string{}
		if len(p.Secret) > 0 {
			if err := e.Unseal(p.Secret, "provider/"+p.ID, &sec); err != nil {
				return err
			}
		}
		d, err := provider.New(p.Type, p.ID, p.Root, p.Params, sec)
		if err == nil {
			var n string
			if n, err = engine.LatestBackup(ctx, d); err == nil {
				fmt.Printf("  %-20s %s\n", p.Name, n)
				if n > latest {
					best, latest = d, n
				}
			}
		}
		if err != nil {
			fmt.Printf("  %-20s %v\n", p.Name, err)
		}
	}
	if best == nil {
		return errors.New("żaden provider nie ma kopii bazy")
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	if err := engine.Restore(ctx, best, latest, k.Key, dbPath(data)); err != nil {
		os.Remove(dbPath(data))
		return err
	}
	// Nowa tożsamość: stary node mógł zapisać coś po tej kopii i jego numeracja
	// nie może się powtórzyć.
	err = create(cfg, name, data, "", nil, &secrets{Seed: cluster.NewKey(), Key: k.Key}, func(s *store.Store, _ *cluster.Identity) error { return nil })
	if err == nil {
		fmt.Println("Odtworzono z", latest+". Zmiany nowsze niż ta kopia przepadły, chyba że zna je inny node.")
		fmt.Println("Zaloguj się dawnym kontem. Foldery lokalne ze starego serwera przejmiesz w panelu.")
	}
	return err
}

func passwd(cfg, user string) error {
	c, err := config.Load(cfg)
	if err != nil {
		return err
	}
	unlock, err := lock(c.Node.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	sec, id, err := loadSecrets(c)
	if err != nil {
		return err
	}
	if sec.Guest {
		return guestPasswd(c, id)
	}
	s, err := store.Open(dbPath(c.Node.DataDir), id.ID)
	if err != nil {
		return err
	}
	defer s.Close()
	var u store.User
	if err := s.Get(store.KUser, user, &u); err != nil {
		return err
	}
	p, err := ask("Nowe hasło: ")
	if err != nil {
		return err
	}
	if err := panel.SetPassword(&u, p); err != nil {
		return err
	}
	u.TOTP, u.Recovery, u.Passkeys, u.Disabled = nil, nil, nil, false
	return s.Put(store.Write{Kind: store.KUser, Key: user, Doc: u})
}

func loadSecrets(c *config.Config) (*secrets, *cluster.Identity, error) {
	b, err := os.ReadFile(filepath.Join(c.Node.DataDir, "secret.json"))
	if err != nil {
		return nil, nil, fmt.Errorf("brak tożsamości node'a, użyj init albo join: %w", err)
	}
	s := &secrets{}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, nil, err
	}
	id, err := cluster.LoadIdentity(s.Seed)
	return s, id, err
}

// lock pilnuje, żeby dwa procesy nie używały jednej bazy.
func lock(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("junk-cloud już działa na tym folderze danych")
	}
	return func() { f.Close() }, nil
}

func run(path string) error {
	c, err := config.Load(path)
	if err != nil {
		return err
	}
	unlock, err := lock(c.Node.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	sec, id, err := loadSecrets(c)
	if err != nil {
		return err
	}
	if sec.Guest {
		return runGuest(c, id)
	}
	s, err := store.Open(dbPath(c.Node.DataDir), id.ID)
	if err != nil {
		return err
	}
	defer s.Close()
	cache, err := engine.OpenCache(filepath.Join(c.Node.DataDir, "cache"), c.CacheBytes)
	if err != nil {
		return err
	}
	e := engine.New(s, cache, sec.Key)
	swapped := make(chan struct{})
	up := update.NewTarget(c.Node.DataDir, version, func() { close(swapped) })
	cl := &cluster.Cluster{ID: id, S: s, E: e, Name: c.Node.Name, Key: sec.Key, Version: version, Up: up, Static: c.Cluster.Peers}
	if cl.Static == nil {
		cl.Static = map[string]string{}
	}
	if b, err := s.LocalGet("bootstrap"); err == nil {
		fp, addr, _ := strings.Cut(string(b), " ")
		var n store.Node
		if s.Get(store.KNode, fp[:32], &n) != nil { // pierwszy start po join
			if err := s.ApplyRemote([]store.Rec{{Kind: store.KNode, Key: fp[:32], Node: fp[:32], HLC: 1,
				Doc: json.RawMessage(fmt.Sprintf(`{"id":%q,"cert":%q}`, fp[:32], fp))}}, nil); err != nil {
				return err
			}
		}
		if cl.Static[fp[:32]] == "" {
			cl.Static[fp[:32]] = addr
		}
	}
	e.Peers = cl
	s.OnChange = e.Changed
	s.OnLocal = func(r []store.Rec) { cl.Broadcast(r, "") }

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Każda usługa może słuchać na kilku adresach.
	listen := func(what, addrs string) (ls []net.Listener, err error) {
		for _, a := range strings.Split(addrs, ",") {
			if a = strings.TrimSpace(a); a == "" {
				continue
			}
			ln, err := net.Listen("tcp", a)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", what, err)
			}
			log.Printf("%s: %s", what, a)
			ls = append(ls, ln)
		}
		if len(ls) == 0 {
			log.Printf("%s: wyłączone", what)
		}
		return ls, nil
	}
	lc, err := listen("sieć node'ów", c.Cluster.Listen)
	if err != nil {
		return err
	}
	ls, err := listen("S3", c.S3.Listen)
	if err != nil {
		return err
	}
	lp, err := listen("panel", c.Panel.Listen)
	if err != nil {
		return err
	}
	ld, err := listen("WebDAV", c.WebDAV.Listen)
	if err != nil {
		return err
	}
	lf, err := listen("SFTP", c.SFTP.Listen)
	if err != nil {
		return err
	}
	// Port 445 bywa zajęty przez systemową Sambę. To nie powód, żeby nie
	// działała reszta: wystarczy nie ogłaszać tego adresu.
	var lm []net.Listener
	var smbOn []string
	for _, a := range strings.Split(c.SMB.Listen, ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		l, err := listen("Samba", a)
		if err != nil {
			log.Print("uwaga: ", err)
			s.Event("warn", "samba", "nie działa na %s: %v", a, err)
			continue
		}
		lm, smbOn = append(lm, l...), append(smbOn, a)
	}
	if len(c.OldFTP) > 0 {
		log.Print("FTP: usługi już nie ma; użyj SFTP, a sekcję [ftp] usuń z pliku ustawień")
	}
	var sftp *gate.SFTP
	svc := store.Services{S3: c.S3.Listen, S3TLS: c.S3.TLSCert != "", Panel: c.Panel.Listen, PanelTLS: c.Panel.TLSCert != "",
		DAV: c.WebDAV.Listen, DAVTLS: c.WebDAV.TLSCert != "", SFTP: c.SFTP.Listen, SMB: strings.Join(smbOn, ", "), DAVWeb: true, Cluster: c.Cluster.Listen, Site: c.Panel.Site}
	if len(lf) > 0 {
		if sftp, err = gate.NewSFTP(e, filepath.Join(c.Node.DataDir, "ssh_host_key")); err != nil {
			return fmt.Errorf("SFTP: %w", err)
		}
		svc.SSHKey = sftp.FP
	}
	me := store.Node{ID: id.ID, Name: c.Node.Name, Svc: svc, Cert: id.FP, Advertise: strings.Join(c.Cluster.Advertise, ","), S3URL: c.S3.PublicURL, Location: c.Node.Location}
	var old store.Node
	if s.Get(store.KNode, id.ID, &old) == nil {
		if old.Revoked {
			return errors.New("ten node został odłączony od sieci; dołącz ponownie z nowym folderem danych")
		}
		me = me.Named(old)
	}
	cl.Start(ctx, lc...)
	if old != me {
		if err := s.Put(store.Write{Kind: store.KNode, Key: id.ID, Doc: me}); err != nil {
			return err
		}
	}
	if err := e.Start(ctx); err != nil {
		return err
	}
	api := s3api.New(e, sec.Key, filepath.Join(c.Node.DataDir, "thumbs"))
	api.Tunnel, api.Page = cl.ServeTunnel, panel.LinkPage()
	files := &dav.Server{E: e}
	api.DAV = files
	fr := &front{s: s, h: api, dir: c.Node.DataDir, fixed: c.Node.Proxies}
	p := &panel.Panel{S: s, E: e, C: cl, Cfg: c, Key: sec.Key, API: api, Front: fr, Up: up, Releases: &update.Store{Dir: filepath.Join(c.Node.DataDir, "updates", "wydania")},
		Files: map[string][]byte{"api.md": apiDoc, "junkcloud.js": jsClient}, Rescue: rescueDoc}
	ph := p.Init()
	if c.Panel.Site != "" {
		api.Site, api.Panel = c.Panel.Site, ph
	}
	errc := make(chan error, 16)
	for _, ln := range lf {
		go func() { report(ctx, errc, sftp.Serve(ctx, ln)) }()
	}
	if len(lm) > 0 {
		m, err := smb.New(e, filepath.Join(c.Node.DataDir, "smb-tmp"))
		if err != nil {
			return fmt.Errorf("Samba: %w", err)
		}
		for _, ln := range lm {
			go func() { report(ctx, errc, m.Serve(ctx, ln)) }()
		}
	}
	var srvs []*http.Server
	serve := func(lns []net.Listener, h http.Handler, sv config.Service) error {
		if len(lns) == 0 {
			return nil
		}
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
		if sv.TLSCert != "" {
			get := certLoader(sv.TLSCert, sv.TLSKey)
			if _, err := get(nil); err != nil {
				return err
			}
			srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: get}
		}
		srvs = append(srvs, srv)
		for _, ln := range lns {
			go func() {
				if sv.TLSCert != "" {
					errc <- srv.ServeTLS(ln, "", "")
				} else {
					errc <- srv.Serve(ln)
				}
			}()
		}
		return nil
	}
	if err := errors.Join(serve(ls, api, c.S3.Service), serve(lp, ph, c.Panel.Service), serve(ld, files, c.WebDAV)); err != nil {
		return err
	}
	fr.start()
	go alert.Loop(ctx, e)
	go periodic(ctx, e, api)
	s.Event("info", "node", "start, wersja %s", version)
	up.Healthy()
	select {
	case <-ctx.Done():
		log.Print("zamykanie…")
	case <-swapped:
		time.Sleep(time.Second) // odpowiedź dla panelu
		err = restarting(up.Exe())
		stop()
	case err = <-errc:
		stop()
	}
	sh, f := context.WithTimeout(context.Background(), 15*time.Second)
	defer f()
	fr.stop(sh)
	for _, x := range srvs {
		if x.Shutdown(sh) != nil {
			x.Close()
		}
	}
	done := make(chan struct{})
	go func() { cl.Wait(); e.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		// Nie czekamy, aż ubije nas systemd: usługa wróci szybciej, a w logu
		// zostanie, co blokowało. Niedokończone wysyłki ruszą po starcie.
		log.Print("zamykanie trwa za długo, kończę; trwają:")
		b := make([]byte, 1<<20)
		os.Stderr.Write(b[:runtime.Stack(b, true)])
		if r, ok := err.(restarting); ok {
			r.exec()
		}
		os.Exit(0)
	}
	return err
}

// report przekazuje błąd usługi; zwykłe zamknięcie to nie błąd.
func report(ctx context.Context, c chan<- error, err error) {
	if ctx.Err() == nil {
		c <- errors.Join(err, errors.New("usługa plików przestała działać"))
	}
}

// certLoader wczytuje certyfikat ponownie, gdy plik się zmieni (odnowienie).
func certLoader(cert, key string) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	var mu sync.Mutex
	var cur *tls.Certificate
	var mod time.Time
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		st, err := os.Stat(cert)
		if err == nil && (cur == nil || !st.ModTime().Equal(mod)) {
			var x tls.Certificate
			if x, err = tls.LoadX509KeyPair(cert, key); err == nil {
				cur, mod = &x, st.ModTime()
			}
		}
		if cur != nil {
			return cur, nil // w trakcie podmiany plików działa poprzedni
		}
		return nil, fmt.Errorf("certyfikat TLS: %w", err)
	}
}

// periodic: porzucone uploady i kopia bazy: minutę po zmianie ustawień,
// a po samych zmianach plików najwyżej co godzinę.
func periodic(ctx context.Context, e *engine.Engine, api *s3api.Server) {
	retry := time.Time{}
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
		if n%60 == 0 {
			api.AbortStale()
			api.TrimThumbs()
		}
		if time.Now().Before(retry) || !e.Settled() || !e.Leader() || !e.BackupDue(time.Now()) {
			continue
		}
		if err := e.Backup(ctx); err != nil && ctx.Err() == nil {
			e.S.Event("error", "kopia bazy", "%v", err)
			retry = time.Now().Add(15 * time.Minute)
		}
	}
}
