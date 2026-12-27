// Package config czyta plik ustawień jednego node'a.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

type Service struct {
	Listen  string `toml:"listen"`
	TLSCert string `toml:"tls_cert"`
	TLSKey  string `toml:"tls_key"`
}

type Config struct {
	Node struct {
		Name     string `toml:"name"`
		Location string `toml:"location"`
		DataDir  string `toml:"data_dir"`
		// Proxies: serwery proxy, którym wierzymy w X-Real-IP (127.0.0.1 zawsze).
		Proxies []string `toml:"proxies"`
	} `toml:"node"`
	S3 struct {
		Service
		PublicURL string `toml:"public_url"`
	} `toml:"s3"`
	Panel struct {
		Service
		Site string `toml:"site"`
	} `toml:"panel"`
	WebDAV Service `toml:"webdav"`
	SFTP   struct {
		Listen string `toml:"listen"`
	} `toml:"sftp"`
	// SMB działa tylko w sieci prywatnej: serwer odrzuca adresy z internetu.
	SMB struct {
		Listen string `toml:"listen"`
	} `toml:"smb"`
	// OldFTP: usługa usunięta w 0.9.0; stary plik ustawień ma się dalej wczytać.
	OldFTP  map[string]any `toml:"ftp"`
	Cluster struct {
		Listen    string            `toml:"listen"`
		Advertise []string          `toml:"advertise"`
		Peers     map[string]string `toml:"peers"`
	} `toml:"cluster"`
	Cache struct {
		Size string `toml:"size"`
	} `toml:"cache"`
	CacheBytes int64 `toml:"-"`
}

const Template = `# Ustawienia tego node'a junk-cloud. Zmiany działają po restarcie usługi.
# Każda usługa ma własny adres "host:port". Host to adres karty sieciowej, na
# której ma słuchać: np. adres VPN-u, 127.0.0.1 (tylko ten serwer) albo 0.0.0.0.
# Kilka adresów rozdziel przecinkiem: "127.0.0.1:7772, 10.8.0.1:7772".
# Pusty listen wyłącza usługę. Nowy certyfikat TLS jest wczytywany bez restartu.

[node]
name = %q
location = ""          # dowolny opis, np. "Warszawa"
data_dir = %q
proxies = []           # adresy IP reverse proxy na innych maszynach, np. ["192.168.1.2"]

[s3]                    # dostęp dla aplikacji
listen = "127.0.0.1:7771"
public_url = ""        # adres z zewnątrz; wygodniej ustawić go w panelu (Serwery)
tls_cert = ""          # opcjonalnie; bez TLS nie wystawiaj poza VPN i localhost
tls_key = ""

[panel]                 # panel webowy
listen = "127.0.0.1:7772"
tls_cert = ""
tls_key = ""
# Wspólna strona panelu na Cloudflare, np. "https://cloud.example.com". Po jej
# wpisaniu panel i jego API działają też pod adresem S3: https://…/-/panel/
site = %q

# WebDAV, SFTP i Samba pokazują tylko buckety, które wystawisz w panelu.
# Login i hasło tworzysz w panelu: Dostęp → Nowy dostęp.
[webdav]
listen = "127.0.0.1:7774"
tls_cert = ""
tls_key = ""

[sftp]
listen = "127.0.0.1:7775"

[smb]                   # Samba (dysk sieciowy), tylko w sieci lokalnej i VPN
listen = ""            # np. "10.8.0.1:445"; Windows i macOS oczekują portu 445

[cluster]               # synchronizacja między node'ami (zawsze szyfrowana)
listen = ""            # np. "10.8.0.1:7773"; zostaw puste na serwerze bez portów
advertise = []         # adresy, pod którymi widzą nas inni, np. ["10.8.0.1:7773"]

[cluster.peers]         # wymuszony adres innego node'a, np. przez VPN
# "nazwa-node-a" = "10.8.0.2:7773"

[cache]
size = "10GB"
`

func Size(s string) (int64, error) {
	t := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	for _, u := range []struct {
		n string
		m int64
	}{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}, {"", 1}} {
		if x, ok := strings.CutSuffix(t, u.n); ok {
			f, err := strconv.ParseFloat(x, 64)
			if err != nil || f < 0 {
				break
			}
			return int64(f * float64(u.m)), nil
		}
	}
	return 0, fmt.Errorf("zły rozmiar %q (przykład: 20GB)", s)
}

func Load(path string) (*Config, error) {
	c := &Config{}
	md, err := toml.DecodeFile(path, c)
	if err != nil {
		return nil, err
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("%s: nieznane ustawienie %s", path, u[0])
	}
	if c.Node.Name == "" || !filepath.IsAbs(c.Node.DataDir) {
		return nil, fmt.Errorf("%s: [node] wymaga name i pełnej ścieżki data_dir", path)
	}
	if c.Cache.Size == "" {
		c.Cache.Size = "10GB"
	}
	if c.CacheBytes, err = Size(c.Cache.Size); err != nil {
		return nil, err
	}
	if c.CacheBytes < 256<<20 {
		return nil, fmt.Errorf("cache musi mieć co najmniej 256MB")
	}
	for _, s := range []Service{c.S3.Service, c.Panel.Service, c.WebDAV} {
		if (s.TLSCert == "") != (s.TLSKey == "") {
			return nil, fmt.Errorf("tls_cert i tls_key trzeba podać razem")
		}
	}
	for _, x := range c.Node.Proxies {
		if net.ParseIP(x) == nil {
			return nil, fmt.Errorf("[node] proxies: %q to nie adres IP", x)
		}
	}
	if c.Panel.Site != "" {
		c.Panel.Site = strings.ToLower(strings.TrimRight(c.Panel.Site, "/"))
		u, err := url.Parse(c.Panel.Site)
		if err != nil || u.Scheme != "https" || !strings.Contains(u.Hostname(), ".") || c.Panel.Site != "https://"+u.Host {
			return nil, fmt.Errorf("[panel] site ma mieć postać https://cloud.example.com")
		}
	}
	return c, nil
}

const guestTemplate = `# Skarbiec junk-cloud: ten komputer tylko przechowuje zaszyfrowane kawałki.
# Limity ustawisz w panelu. Zmiany w tym pliku działają po restarcie usługi.

[node]
name = %q
data_dir = %q

[panel]                 # panel skarbca; kilka adresów rozdziel przecinkiem
listen = %q
`

// WriteGuest zapisuje ustawienia skarbca.
func WriteGuest(path, name, data string, ips ...string) error {
	l := "127.0.0.1:7772"
	for _, ip := range ips {
		l += ", " + net.JoinHostPort(ip, "7772")
	}
	return create(path, fmt.Sprintf(guestTemplate, name, data, l))
}

// Write zapisuje nowy plik ustawień. ips to prywatne adresy tego serwera, na
// których mają słuchać usługi; pierwszy z nich służy też sieci node'ów.
func Write(path, name, data, site string, ips ...string) error {
	t := fmt.Sprintf(Template, name, data, site)
	if len(ips) > 0 {
		smb := []string{}
		for _, ip := range ips {
			smb = append(smb, net.JoinHostPort(ip, "445"))
		}
		t = strings.Replace(t, "[smb]                   # Samba (dysk sieciowy), tylko w sieci lokalnej i VPN\nlisten = \"\"", "[smb]                   # Samba (dysk sieciowy), tylko w sieci lokalnej i VPN\nlisten = "+strconv.Quote(strings.Join(smb, ", ")), 1)
		for _, port := range []string{"7771", "7772", "7774", "7775"} {
			l := "127.0.0.1:" + port
			for _, ip := range ips {
				l += ", " + net.JoinHostPort(ip, port)
			}
			t = strings.Replace(t, `listen = "127.0.0.1:`+port+`"`, "listen = "+strconv.Quote(l), 1)
		}
		a := strconv.Quote(net.JoinHostPort(ips[0], "7773"))
		head, tail, _ := strings.Cut(t, "[cluster]") // nie [smb], które też ma puste listen
		t = head + "[cluster]" + strings.Replace(tail, `listen = ""  `, "listen = "+a+"  ", 1)
		t = strings.Replace(t, "advertise = []  ", "advertise = ["+a+"]  ", 1)
	}
	return create(path, t)
}

func create(path, t string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(t)
	return err
}
