package panel

import (
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"junkcloud/internal/cluster"
	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/nodes"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

// Konto znajomego: własne buckety na dyskach, które wskazał administrator. Każda
// operacja sprawdza właściciela, a odpowiedzi składane są od zera z tego, co
// wolno pokazać. Nowe pola bazy nie trafią tu więc przypadkiem.

const (
	friendBuckets = 20
	friendKeys    = 50
	friendChunk   = 32 << 20
	friendDays    = 30
)

var friendName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,19}$`)

func isFriend(u *store.User) bool { return u.Role == store.Friend }

// owns: znajomy sięga tylko do swoich bucketów; cudze dla niego nie istnieją.
func (p *Panel) owns(u *store.User, bucket string) error {
	if !isFriend(u) {
		return nil
	}
	var b store.Bucket
	if err := p.S.Get(store.KBucket, bucket, &b); err != nil || b.Owner != u.Name {
		return store.ErrNotFound
	}
	return nil
}

func (p *Panel) ownsKey(u *store.User, id string) error {
	if !isFriend(u) {
		return nil
	}
	var k store.S3Key
	if err := p.S.Get(store.KS3Key, id, &k); err != nil || k.Owner != u.Name {
		return store.ErrNotFound
	}
	return nil
}

// friendKey sprawdza klucz zakładany lub zmieniany przez znajomego.
func (p *Panel) friendKey(u *store.User, k *store.S3Key) error {
	if !isFriend(u) {
		k.Friend = false
		return nil
	}
	k.Friend = true
	for _, b := range k.Buckets { // także "*"
		if p.owns(u, b) != nil {
			return bad("Nie masz bucketu " + b + ".")
		}
	}
	if k.ID != "" {
		return p.ownsKey(u, k.ID)
	}
	ks, err := store.All[store.S3Key](p.S, store.KS3Key)
	n := 0
	for _, x := range ks {
		if x.Owner == u.Name {
			n++
		}
	}
	if n >= friendKeys {
		return bad("Masz już najwięcej kluczy, ile można. Usuń nieużywane.")
	}
	return err
}

// friendBucket sprawdza bucket zapisywany przez znajomego.
func (p *Panel) friendBucket(u *store.User, b *store.Bucket, fresh bool) error {
	if fresh {
		bs, err := store.All[store.Bucket](p.S, store.KBucket)
		if err != nil {
			return err
		}
		n := 0
		for _, x := range bs {
			if x.Owner == u.Name {
				n++
			}
		}
		if n >= friendBuckets {
			return bad("Masz już najwięcej bucketów, ile można.")
		}
	}
	b.Encrypt = true
	if b.Ack == "fast" {
		return bad("Tryb szybki nie działa na udostępnionych dyskach.")
	}
	if b.ChunkSize > friendChunk || b.KeepDays > friendDays {
		return bad("Kawałek może mieć najwyżej 32 MiB, a stare wersje trzyma się do 30 dni.")
	}
	for _, s := range b.Mirror {
		for _, id := range s {
			if _, ok := u.Grant(id); !ok {
				return bad("Nie masz dostępu do jednego z wybranych dysków.")
			}
		}
	}
	return nil
}

// friendGrants sprawdza przełączniki ustawione przez administratora.
func (p *Panel) friendGrants(l []store.Grant) ([]store.Grant, error) {
	ps, err := store.All[store.Provider](p.S, store.KProvider)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i, g := range l {
		x, ok := ps[g.Provider]
		if !ok || seen[g.Provider] || g.Max < 0 {
			return nil, bad("Nieznany dysk albo zły limit.")
		}
		seen[g.Provider] = true
		if l[i].Own = g.Own && x.Type == cluster.GuestType; !l[i].Own && g.Max == 0 {
			return nil, bad("Podaj limit miejsca na dysku " + x.Name + ".")
		}
	}
	return l, nil
}

// friendComes: nowe konto nie może odziedziczyć niczego po dawnym o tej nazwie.
func (p *Panel) friendComes(u *store.User) error {
	bs, e1 := store.All[store.Bucket](p.S, store.KBucket)
	ks, e2 := store.All[store.S3Key](p.S, store.KS3Key)
	for _, b := range bs {
		if b.Owner == u.Name || strings.HasPrefix(b.Name, u.BucketPrefix()) {
			return bad("Istnieje już bucket " + b.Name + ", który przypadłby temu kontu. Wybierz inną nazwę konta.")
		}
	}
	for _, k := range ks {
		if k.Owner == u.Name {
			return bad("Istnieją klucze S3 dawnego konta o tej nazwie. Wybierz inną nazwę.")
		}
	}
	return errors.Join(e1, e2)
}

// friendLeaves: razem z kontem znikają jego klucze. Buckety trzeba usunąć
// wcześniej, bo bez właściciela przestałby je obejmować limit.
func (p *Panel) friendLeaves(name string) ([]store.Write, error) {
	var u store.User
	if err := p.S.Get(store.KUser, name, &u); err != nil || !isFriend(&u) {
		return nil, nil
	}
	bs, e1 := store.All[store.Bucket](p.S, store.KBucket)
	ks, e2 := store.All[store.S3Key](p.S, store.KS3Key)
	if err := errors.Join(e1, e2); err != nil {
		return nil, err
	}
	for _, b := range bs {
		if b.Owner == name {
			return nil, bad("To konto ma jeszcze bucket " + b.Name + ". Usuń go najpierw albo tylko zablokuj konto.")
		}
	}
	ws, err := p.dropLinks(func(l store.Link) bool { return l.Owner == name })
	if err != nil {
		return nil, err
	}
	for id, k := range ks {
		if k.Owner == name {
			ws = append(ws, store.Write{Kind: store.KS3Key, Key: id})
		}
	}
	return ws, nil
}

type friendProv struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Type     string            `json:"type"` // own | shared
	State    string            `json:"state"`
	MaxBytes int64             `json:"max_bytes"`
	Status   engine.ProvStatus `json:"status"`
	Used     []string          `json:"used_by"`
	Has      []string          `json:"has_secrets"`
}

type friendNode struct {
	ID     string                 `json:"id"`
	Name   string                 `json:"name"`
	Me     bool                   `json:"me"`
	Status cluster.PeerStatus     `json:"status"`
	Addr   store.Addr             `json:"addr"` // puste
	URLs   map[string][]nodes.URL `json:"urls"`
}

func (p *Panel) friendState(u *store.User) (any, error) {
	ps, e1 := store.All[store.Provider](p.S, store.KProvider)
	bs, e2 := store.All[store.Bucket](p.S, store.KBucket)
	ns, e3 := store.All[store.Node](p.S, store.KNode)
	ks, e4 := store.All[store.S3Key](p.S, store.KS3Key)
	as, e5 := store.All[store.Addr](p.S, store.KAddr)
	objs, e6 := p.S.Objects()
	used, e7 := p.E.FriendUse(u)
	if err := errors.Join(e1, e2, e3, e4, e5, e6, e7); err != nil {
		return nil, err
	}
	var sum engine.Summary
	type bOut struct {
		store.Bucket
		Key     []byte `json:"key,omitempty"`
		Objects int64  `json:"objects"`
		Bytes   int64  `json:"bytes"`
	}
	bucks := []bOut{}
	names := map[string][]string{}
	shown := map[string]bool{}
	for _, b := range bs {
		if b.Owner != u.Name {
			continue
		}
		bucks = append(bucks, bOut{Bucket: b, Objects: objs[b.Name].N, Bytes: objs[b.Name].Bytes})
		sum.Objects += objs[b.Name].N
		sum.Bytes += objs[b.Name].Bytes
		sets, err := p.S.Cover(b.Name)
		if err != nil {
			return nil, err
		}
		for _, c := range sets {
			n := int64(0)
			for _, s := range b.Mirror {
				if c.On(s) {
					n++
				} else {
					sum.Missing += c.N
				}
			}
			if n == 1 && len(b.Mirror) > 1 {
				sum.AtRisk += c.N
			}
			if n == 0 {
				sum.NoCopy += c.N
			}
		}
		for _, s := range b.Mirror {
			for _, id := range s {
				names[id] = append(names[id], b.Name)
				shown[id] = true
			}
		}
	}
	for _, g := range u.Grants {
		shown[g.Provider] = true
	}
	provs := []friendProv{}
	for id := range shown {
		x, ok := ps[id]
		if !ok {
			continue
		}
		g, granted := u.Grant(id)
		live := p.E.ProvLive(id)
		o := friendProv{ID: id, Name: x.Name, Type: "shared", State: x.State, MaxBytes: g.Max, Used: names[id], Has: []string{}}
		o.Status = engine.ProvStatus{Health: provider.Health{State: live.State}, Bytes: used[id]}
		if g.Own {
			o.Type, o.Status.Usage = "own", live.Usage
		}
		if !granted { // cofnięty dostęp: dane zostają, nowe nie wejdą
			o.State = "readonly"
		}
		provs = append(provs, o)
	}
	nodeL, public := []friendNode{}, false
	st := p.C.Status()
	for id, n := range ns {
		if n.Revoked {
			continue
		}
		o := friendNode{ID: id, Name: n.Name, Me: id == p.S.Node, URLs: map[string][]nodes.URL{}}
		o.Status = cluster.PeerStatus{ID: id, Online: o.Me || st[id].Online}
		for svc, l := range nodes.URLs(n, as[id]) {
			if l = nodes.Outside(l); len(l) > 0 {
				o.URLs[svc], public = l, true
			}
		}
		// Samba działa tylko w sieci lokalnej lub VPN, więc znajomy, który w niej
		// jest, musi znać ten adres. Innych prywatnych adresów nie pokazujemy.
		if l := nodes.URLs(n, as[id])["smb"]; len(o.URLs) > 0 && len(l) > 0 {
			o.URLs["smb"] = l
		}
		if o.Me || len(o.URLs) > 0 {
			nodeL = append(nodeL, o)
		}
	}
	for i, o := range nodeL { // sieć tylko w VPN: adresy serwera, z którym już rozmawia
		if !public && o.Me {
			nodeL[i].URLs = nodes.URLs(ns[o.ID], as[o.ID])
		}
	}
	keys := []store.S3Key{}
	for _, k := range ks {
		if k.Owner == u.Name {
			k.Secret = nil
			keys = append(keys, k)
		}
	}
	sort.Slice(provs, func(i, j int) bool { return provs[i].Name < provs[j].Name })
	sort.Slice(bucks, func(i, j int) bool { return bucks[i].Name < bucks[j].Name })
	sort.Slice(nodeL, func(i, j int) bool { return nodeL[i].Name < nodeL[j].Name })
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name < keys[j].Name })
	fav := []string{}
	p.S.Get(store.KFav, u.Name, &fav)
	fav = slices.DeleteFunc(fav, func(n string) bool { return p.owns(u, n) != nil })
	links, err := p.linksOf(u)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"me":      map[string]any{"name": u.Name, "role": u.Role, "totp": len(u.TOTP) > 0, "passkeys": passkeyList(u), "prefix": u.BucketPrefix()},
		"summary": sum, "providers": provs, "buckets": bucks, "nodes": nodeL, "guests": []any{}, "keys": keys, "users": []any{}, "events": []any{}, "links": links,
		"kit": kitInfo{}, "alerts": "", "fav": fav, "config": map[string]any{"version": p.C.Version},
	}, nil
}

func (p *Panel) userObjects(u *store.User, q url.Values) (any, error) {
	if err := p.owns(u, q.Get("bucket")); err != nil {
		return nil, err
	}
	return p.objects(q)
}

// bucketKey oddaje klucz bucketu: administratorowi każdego, znajomemu jego.
func (p *Panel) bucketKey(_ http.ResponseWriter, _ *http.Request, u *store.User, in struct{ Name, Pass string }) (any, error) {
	if u.Role != "admin" && !isFriend(u) {
		return nil, httpErr{403, "Twoja rola na to nie pozwala."}
	}
	if err := p.owns(u, in.Name); err != nil {
		return nil, err
	}
	if err := p.confirm(u, in.Pass); err != nil {
		return nil, err
	}
	var b store.Bucket
	if err := p.S.Get(store.KBucket, in.Name, &b); err != nil {
		return nil, err
	}
	if !b.Encrypt {
		return nil, bad("Ten bucket nie jest szyfrowany.")
	}
	k, err := crypt.OpenBox(p.Key, b.Key, "bucket/"+b.Name)
	p.S.Event("warn", "klucze", "%s pobrał(a) klucz bucketu %s", u.Name, b.Name)
	return map[string]string{"key": hex.EncodeToString(k)}, err
}

type grantOut struct {
	store.Grant
	Used int64 `json:"used"`
}

func (p *Panel) grantsOf(u *store.User) (o []grantOut) {
	if !isFriend(u) {
		return nil
	}
	used, _ := p.E.FriendUse(u)
	for _, g := range u.Grants {
		o = append(o, grantOut{g, used[g.Provider]})
	}
	return o
}
