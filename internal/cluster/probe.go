package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"junkcloud/internal/nodes"
	"junkcloud/internal/store"
)

// Probe to wynik sprawdzenia "z zewnątrz": robi je inny serwer sieci, bo swój
// publiczny adres serwer często widzi inaczej niż reszta świata.
type Probe struct {
	By    string            `json:"by"` // kto sprawdzał
	Addr  store.Addr        `json:"addr"`
	Notes map[string]string `json:"notes"`
	Error string            `json:"error,omitempty"`
	Open  map[string]bool   `json:"open"` // porty TCP
}

type probeReq struct {
	Domain string
	IP     string
	Ports  []int
}

func (c *Cluster) serveProbe(from string, w http.ResponseWriter, r *http.Request) {
	var q probeReq
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&q) != nil || len(q.Ports) > 10 {
		http.Error(w, "złe dane", 400)
		return
	}
	var n store.Node
	if err := c.S.Get(store.KNode, from, &n); err != nil {
		fail(w, err)
		return
	}
	json.NewEncoder(w).Encode(probe(r.Context(), c.myName(), n, q))
}

func probe(ctx context.Context, by string, n store.Node, q probeReq) Probe {
	p := Probe{By: by, Open: map[string]bool{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	if net.ParseIP(q.IP) != nil {
		for _, port := range q.Ports {
			wg.Go(func() {
				a := strconv.Itoa(port)
				conn, err := (&net.Dialer{Timeout: 4 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(q.IP, a))
				if err == nil {
					conn.Close()
				}
				mu.Lock()
				p.Open[a] = err == nil
				mu.Unlock()
			})
		}
	}
	if q.Domain != "" {
		a, notes, err := nodes.Detect(ctx, n, q.Domain)
		p.Addr, p.Notes = a, notes
		if err != nil {
			p.Error = err.Error()
		}
	}
	wg.Wait()
	return p
}

// ProbeMe prosi inny serwer o sprawdzenie domeny i portów tego node'a.
// Preferuje serwery publiczne. Bez innych serwerów sprawdza sam (By == "").
func (c *Cluster) ProbeMe(ctx context.Context, domain, ip string, ports []int) (Probe, error) {
	var me store.Node
	if err := c.S.Get(store.KNode, c.ID.ID, &me); err != nil {
		return Probe{}, err
	}
	q := probeReq{domain, ip, ports}
	b, _ := json.Marshal(q)
	ids := c.Online()
	as, _ := store.All[store.Addr](c.S, store.KAddr)
	slices.SortFunc(ids, func(a, b string) int { return len(as[b].S3) - len(as[a].S3) })
	for _, id := range ids {
		x, f := context.WithTimeout(ctx, 20*time.Second)
		rs, err := c.call(x, id, "ctl", "POST", "/probe", bytes.NewReader(b), int64(len(b)))
		if err == nil {
			var p Probe
			err = json.NewDecoder(io.LimitReader(rs.Body, 64<<10)).Decode(&p)
			rs.Body.Close()
			if err == nil {
				f()
				return p, nil
			}
		}
		f()
	}
	return probe(ctx, "", me, q), nil
}
