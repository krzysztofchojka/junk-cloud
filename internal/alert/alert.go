// Package alert wysyła powiadomienia o trwających problemach.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"junkcloud/internal/engine"
	"junkcloud/internal/store"
)

// Settings leżą w rekordzie meta/alerts; adres jest sekretem, więc zapieczętowany.
type Settings struct {
	Type string `json:"type"` // discord | webhook | ntfy
	URL  []byte `json:"url"`
}

const AAD = "alerts"

func Send(ctx context.Context, typ, url, text string) error {
	ctx, c := context.WithTimeout(ctx, 15*time.Second)
	defer c()
	body, ct := []byte(text), "text/plain; charset=utf-8"
	switch typ {
	case "discord":
		body, _ = json.Marshal(map[string]any{"username": "junk-cloud", "content": text, "allowed_mentions": map[string]any{"parse": []string{}}})
		ct = "application/json"
	case "webhook":
		body, _ = json.Marshal(map[string]string{"source": "junk-cloud", "text": text})
		ct = "application/json"
	}
	q, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("zły adres powiadomień")
	}
	q.Header.Set("Content-Type", ct)
	r, err := http.DefaultClient.Do(q)
	if err != nil {
		return fmt.Errorf("adres powiadomień nie odpowiada") // bez adresu, bo zawiera sekret
	}
	r.Body.Close()
	if r.StatusCode >= 300 {
		return fmt.Errorf("adres powiadomień odpowiedział HTTP %d", r.StatusCode)
	}
	return nil
}

// problems zwraca bieżące kłopoty: stały klucz → opis.
func problems(e *engine.Engine, name func(string) string) map[string]string {
	m := map[string]string{}
	on := map[string]bool{e.S.Node: true}
	for _, n := range e.Peers.Online() {
		on[n] = true
	}
	ps, _ := store.All[store.Provider](e.S, store.KProvider)
	for id, p := range ps {
		if p.State == "dead" {
			continue
		}
		s := e.ProvStatus(id)
		if s.State == "offline" && (p.Node == "" || on[p.Node] || p.Type == "guest") { // o padłym serwerze jest osobna wiadomość
			m["prov/"+id] = "Dysk " + p.Name + " nie odpowiada"
		}
		used, lim := s.Usage.Used, s.Usage.Limit
		if p.MaxBytes > 0 {
			used, lim = s.Bytes, p.MaxBytes
		}
		if lim > 0 && used > lim/100*95 {
			m["full/"+id] = "Dysk " + p.Name + " jest zapełniony w ponad 95%"
		}
	}
	ns, _ := store.All[store.Node](e.S, store.KNode)
	for id, n := range ns {
		if !n.Revoked && !on[id] {
			m["node/"+id] = "Serwer " + n.Name + " jest niedostępny"
		}
	}
	if s, err := e.Summary(); err == nil && s.NoCopy > 0 && s.Uploading == 0 { // wolne wysyłanie to nie awaria
		m["nocopy"] = "Część danych jest tylko w cache serwera " + name(e.S.Node) + " i nie da się jej wysłać na dysk"
	}
	return m
}

const hold = 2 * time.Minute // krótkie mrugnięcia nie budzą nikogo

// watch pamięta, co trwa i co już zgłoszono.
type watch struct {
	since map[string]time.Time
	sent  map[string]string // zgłoszone (przez nas lub innego node'a)
	mine  map[string]bool   // zgłoszone przez nas, więc my ogłaszamy koniec
}

func newWatch() *watch { return &watch{map[string]time.Time{}, map[string]string{}, map[string]bool{}} }

// step porównuje bieżące problemy z poprzednimi. Nieudana wysyłka zostanie
// ponowiona przy następnym wywołaniu.
func (w *watch) step(now time.Time, cur map[string]string, leader bool, send func(string) error) error {
	var lines, start, end []string
	for k, m := range cur {
		if w.since[k].IsZero() {
			w.since[k] = now
		}
		if w.sent[k] == "" && now.Sub(w.since[k]) >= hold {
			if leader {
				lines = append(lines, "🔴 "+m+".")
				start = append(start, k)
			} else {
				w.sent[k] = m
			}
		}
	}
	for k := range w.since {
		if cur[k] == "" {
			// Koniec ogłasza ten, kto zgłosił początek: serwer wysyłający
			// wiadomości mógł sam być tym, który padł.
			if w.mine[k] {
				lines = append(lines, "🟢 Koniec problemu: "+w.sent[k]+".")
				end = append(end, k)
				continue
			}
			delete(w.since, k)
			delete(w.sent, k)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	sort.Strings(lines)
	if err := send(strings.Join(lines, "\n")); err != nil {
		return err
	}
	for _, k := range start {
		w.sent[k], w.mine[k] = cur[k], true
	}
	for _, k := range end {
		delete(w.since, k)
		delete(w.sent, k)
		delete(w.mine, k)
	}
	return nil
}

// Loop wysyła początek i koniec każdego problemu. Robi to jeden node, a gdy
// zniknie, przejmuje kolejny.
func Loop(ctx context.Context, e *engine.Engine) {
	name := func(id string) string {
		var n store.Node
		e.S.Get(store.KNode, id, &n)
		return n.Name
	}
	w, failed, due := newWatch(), false, time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
		var set Settings
		var url string
		if e.S.Get("meta", "alerts", &set) != nil || e.Unseal(set.URL, AAD, &url) != nil {
			w = newWatch()
			continue
		}
		cur := problems(e, name)
		if !e.BackupDue(time.Now()) {
			due = time.Now()
		} else if time.Since(due) > time.Hour {
			cur["backup"] = "Od godziny nie udaje się zapisać kopii bazy na dyskach"
		}
		err := w.step(time.Now(), cur, e.Leader(), func(text string) error { return Send(ctx, set.Type, url, text) })
		if err != nil && !failed {
			e.S.Event("error", "powiadomienia", "%v", err)
		}
		failed = err != nil
	}
}
