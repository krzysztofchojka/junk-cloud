package cluster

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"junkcloud/internal/nodes"
	"junkcloud/internal/store"
)

// Tunel: połączenie sieci przez zwykły adres HTTPS serwera (443), także przez
// reverse proxy. W środku idzie ten sam wzajemny TLS z przypiętym kluczem co na
// porcie 7773, więc proxy niczego nie podejrzy ani nie podstawi. Dzięki temu
// nowy serwer nie potrzebuje VPN-u, a serwer za NAT-em żadnych portów.

// TunnelPath to adres tunelu na porcie S3.
const TunnelPath = "/-/cluster"

const upgrade = "junk-cloud"

type tunnel struct {
	net.Conn
	r    *bufio.Reader
	from net.Addr // nil = adres połączenia
}

func (t *tunnel) Read(b []byte) (int, error) { return t.r.Read(b) }
func (t *tunnel) RemoteAddr() net.Addr {
	if t.from != nil {
		return t.from
	}
	return t.Conn.RemoteAddr()
}

type clientAddr string

func (a clientAddr) Network() string { return "https" }
func (a clientAddr) String() string  { return string(a) }

// ServeTunnel przejmuje zapytanie HTTP i oddaje połączenie sieci. ip to adres
// klienta ustalony z uwzględnieniem proxy.
func (c *Cluster) ServeTunnel(w http.ResponseWriter, r *http.Request, ip string) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), upgrade) {
		http.Error(w, "tu łączą się tylko serwery junk-cloud", http.StatusUpgradeRequired)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "wymagane HTTP/1.1", http.StatusHTTPVersionNotSupported)
		return
	}
	conn.SetDeadline(time.Time{})
	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+upgrade+"\r\n\r\n"); err != nil {
		conn.Close()
		return
	}
	if err := c.accept(&tunnel{conn, rw.Reader, clientAddr(ip)}); err != nil {
		conn.Close()
		log.Printf("sieć: połączenie z %s odrzucone: %v", ip, err)
	}
}

// dialRaw łączy się z "host:port" albo przez tunel z "https://host".
func dialRaw(ctx context.Context, addr string) (net.Conn, error) {
	d := &net.Dialer{KeepAlive: 15 * time.Second}
	if !strings.HasPrefix(addr, "https://") {
		return d.DialContext(ctx, "tcp", addr)
	}
	u, err := url.Parse(addr)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	conn, err := (&tls.Dialer{NetDialer: d, Config: &tls.Config{ServerName: u.Hostname(), NextProtos: []string{"http/1.1"}, RootCAs: tunnelCA}}).
		DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return nil, err
	}
	if t, ok := ctx.Deadline(); ok {
		conn.SetDeadline(t)
	}
	rq, err := http.NewRequest("GET", addr+TunnelPath, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	rq.Header.Set("Connection", "Upgrade")
	rq.Header.Set("Upgrade", upgrade)
	br := bufio.NewReader(conn)
	err = rq.Write(conn)
	if err == nil {
		var rs *http.Response
		if rs, err = http.ReadResponse(br, rq); err == nil && rs.StatusCode != http.StatusSwitchingProtocols {
			err = fmt.Errorf("%s nie przepuszcza połączeń serwerów (HTTP %d); w proxy włącz WebSocket", u.Host, rs.StatusCode)
		}
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return &tunnel{conn, br, nil}, nil
}

// Addrs zwraca adresy, pod którymi node przyjmuje połączenia sieci: najpierw
// ogłoszone (zwykle VPN), potem tunel przez jego publiczny adres.
func Addrs(n store.Node, a store.Addr) (o []string) {
	for _, x := range strings.Split(n.Advertise, ",") {
		if x = strings.TrimSpace(x); x != "" {
			o = append(o, x)
		}
	}
	if s := nodes.PublicS3(n, a); s != "" {
		o = append(o, s)
	}
	return o
}

// MyAddrs to adresy tego node'a dla zaproszeń.
func (c *Cluster) MyAddrs() []string {
	var n store.Node
	var a store.Addr
	c.S.Get(store.KNode, c.ID.ID, &n)
	c.S.Get(store.KAddr, c.ID.ID, &a)
	return Addrs(n, a)
}

// tunnelCA: nil = urzędy systemowe; podmieniają tylko testy.
var tunnelCA *x509.CertPool
