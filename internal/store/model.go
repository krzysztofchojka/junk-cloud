package store

import (
	"database/sql"
	"encoding/json"
	"time"
)

// Rodzaje replikowanych rekordów.
const (
	KNode     = "node"
	KProvider = "provider"
	KBucket   = "bucket"
	KUser     = "user"
	KS3Key    = "s3key"
	KVersion  = "ver"
	KPlace    = "place"
	KTraffic  = "traffic"
	KAddr     = "addr"    // klucz: ID node'a
	KFav      = "fav"     // klucz: konto; ulubione buckety w panelu
	KSession  = "session" // klucz: skrót ciasteczka panelu
	KGuest    = "guest"   // skarbiec znajomego; klucz: ID z jego klucza
	KLink     = "link"    // link do plików; klucz: Link.ID
)

type Node struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Conf      string `json:"conf,omitempty"` // nazwa z pliku ustawień, gdy w panelu jest inna
	Cert      string `json:"cert"`           // sha256 klucza publicznego
	Advertise string `json:"advertise,omitempty"`
	S3URL     string `json:"s3_url,omitempty"`
	Location  string `json:"location,omitempty"`
	Revoked   bool   `json:"revoked,omitempty"`
	// Svc ogłasza sam node przy starcie. Same proste pola: Node musi dać się
	// porównać przez ==.
	Svc Services `json:"svc,omitzero"`
}

// Guest to cudzy komputer, który tylko przechowuje kawałki. Celowo nie jest to
// Node: nie dostaje klucza ani bazy, a wersje, które go nie znają, go odrzucą.
type Guest struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Cert     string `json:"cert"`
	Provider string `json:"provider"`
	Created  int64  `json:"created"`
	Revoked  bool   `json:"revoked,omitempty"`
	Leaving  bool   `json:"leaving,omitempty"` // zapowiedział odejście
}

// Services to adresy nasłuchu z pliku ustawień node'a ("" = wyłączone).
type Services struct {
	S3       string `json:"s3,omitempty"`
	S3TLS    bool   `json:"s3_tls,omitempty"`
	Panel    string `json:"panel,omitempty"`
	PanelTLS bool   `json:"panel_tls,omitempty"`
	DAV      string `json:"webdav,omitempty"`
	DAVTLS   bool   `json:"webdav_tls,omitempty"`
	DAVWeb   bool   `json:"webdav_web,omitempty"` // WebDAV także pod adresem S3, w /-/dav/
	SFTP     string `json:"sftp,omitempty"`
	SSHKey   string `json:"ssh_key,omitempty"` // odcisk klucza serwera SFTP
	SMB      string `json:"smb,omitempty"`
	Cluster  string `json:"cluster,omitempty"`
	Site     string `json:"site,omitempty"` // wspólna strona panelu; API panelu jest wtedy także pod adresem S3
}

// Addr to adresy node'a widziane z zewnątrz, wpisywane w panelu dowolnego
// node'a. Osobny rekord, żeby start node'a ich nie nadpisywał.
type Addr struct {
	Domain string `json:"domain,omitempty"`
	S3     string `json:"s3,omitempty"`
	Panel  string `json:"panel,omitempty"`
	DAV    string `json:"webdav,omitempty"`
	SFTP   string `json:"sftp,omitempty"`
}

type Provider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // local | guest | s3 | filejump
	Root string `json:"root"` // folder junk-cloud u providera
	// Node: dla local właściciel dysku; pusty = każdy node łączy się sam.
	Node     string            `json:"node,omitempty"`
	Params   map[string]string `json:"params,omitempty"`
	Secret   []byte            `json:"secret,omitempty"` // zapieczętowany JSON map[string]string
	Domain   string            `json:"domain,omitempty"` // wspólny punkt awarii, np. ten sam dysk
	MaxBytes int64             `json:"max_bytes,omitempty"`
	MonthUp  int64             `json:"month_up,omitempty"`
	MonthDn  int64             `json:"month_down,omitempty"`
	RateBps  int64             `json:"rate_bps,omitempty"`
	RPM      int               `json:"rpm,omitempty"`
	Parallel int               `json:"parallel,omitempty"`
	State    string            `json:"state,omitempty"` // "" | readonly | dead
	Pack     string            `json:"pack,omitempty"`  // "" = automatycznie | on | off
}

type Bucket struct {
	Name    string `json:"name"`
	Owner   string `json:"owner,omitempty"`
	Profile string `json:"profile"` // streaming | backup | universal
	// Mirror: każda pozycja to jedna kopia; kilka providerów w pozycji = pula.
	Mirror    [][]string `json:"mirror"`
	Encrypt   bool       `json:"encrypt"`
	Key       []byte     `json:"key,omitempty"` // zapieczętowany kluczem klastra
	Ack       string     `json:"ack"`           // fast | safe | all
	ChunkSize int64      `json:"chunk_size"`
	ReadAhead int        `json:"read_ahead"`
	NoCache   bool       `json:"no_cache,omitempty"` // odczyt nie wypycha innych danych
	AskPeers  bool       `json:"ask_peers,omitempty"`
	KeepDays  int        `json:"keep_days"` // karencja starych wersji
	Quota     int64      `json:"quota,omitempty"`
	Created   int64      `json:"created"`
	Share     []string   `json:"share,omitempty"` // dodatkowe usługi: webdav | sftp | smb
}

type User struct {
	Name     string    `json:"name"`
	Role     string    `json:"role"` // admin | operator | viewer | friend
	Hash     []byte    `json:"hash"`
	Salt     []byte    `json:"salt"`
	TOTP     []byte    `json:"totp,omitempty"` // zapieczętowany
	Recovery []string  `json:"recovery,omitempty"`
	Disabled bool      `json:"disabled,omitempty"`
	Passkeys []Passkey `json:"passkeys,omitempty"`
	Grants   []Grant   `json:"grants,omitempty"` // tylko friend
}

// Friend to rola cudzego konta: widzi i zmienia tylko własne buckety i klucze,
// a pisać może wyłącznie na dyski z Grants. Starsze wersje programu nie znają
// tej roli, więc nie wpuszczą jej nigdzie.
const Friend = "friend"

type Grant struct {
	Provider string `json:"provider"`
	Max      int64  `json:"max,omitempty"` // bajty; 0 = bez limitu
	Own      bool   `json:"own,omitempty"` // to skarbiec tej osoby
}

func (u *User) Grant(prov string) (Grant, bool) {
	for _, g := range u.Grants {
		if g.Provider == prov {
			return g, true
		}
	}
	return Grant{}, false
}

// BucketPrefix: tak zaczynają się nazwy bucketów znajomego, więc nie zderzą się
// z cudzymi i nie zdradzą, jakie już istnieją.
func (u *User) BucketPrefix() string { return u.Name + "-" }

type Passkey struct {
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	RP      string          `json:"rp"` // domena, dla której powstał
	Created int64           `json:"created"`
	Cred    json.RawMessage `json:"cred"` // klucz publiczny i flagi (webauthn.Credential)
}

// Traffic to transfer jednego node'a w miesiącu; klucz rekordu: provider/node.
type Traffic struct {
	Month string `json:"m"`
	Up    int64  `json:"u"`
	Down  int64  `json:"d"`
}

type S3Key struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Owner  string `json:"owner"`
	Secret []byte `json:"secret"`
	// Kind: do czego jest ten dostęp: s3 | sftp | webdav | smb. Klucze sprzed
	// 0.9.0 mają "" i działają wszędzie.
	Kind    string   `json:"kind,omitempty"`
	Buckets []string `json:"buckets"` // "*" = wszystkie
	Prefix  string   `json:"prefix,omitempty"`
	Read    bool     `json:"read"`
	Write   bool     `json:"write"`
	Delete  bool     `json:"delete"`
	Expires int64    `json:"expires,omitempty"`
	Off     bool     `json:"off,omitempty"`    // wstrzymany
	Friend  bool     `json:"friend,omitempty"` // właścicielem jest znajomy
}

// For: klucz pasuje do tej usługi.
func (k *S3Key) For(svc string) bool { return k.Kind == "" || k.Kind == svc }

// Link otwiera folder bucketu w przeglądarce każdemu, kto zna adres.
type Link struct {
	ID      string `json:"id"` // losowa końcówka adresu, jedyne zabezpieczenie bez hasła
	Slug    string `json:"slug,omitempty"`
	Title   string `json:"title"`
	Owner   string `json:"owner"`
	Friend  bool   `json:"friend,omitempty"` // właścicielem jest znajomy
	Bucket  string `json:"bucket"`
	Prefix  string `json:"prefix,omitempty"` // "" albo "folder/"
	View    bool   `json:"view"`             // oglądanie i pobieranie
	Upload  bool   `json:"upload"`           // dodawanie nowych plików
	Hash    []byte `json:"hash,omitempty"`   // hasło (argon2id)
	Salt    []byte `json:"salt,omitempty"`
	Expires int64  `json:"expires,omitempty"`
	Max     int64  `json:"max,omitempty"` // najwięcej bajtów jednego wysłanego pliku
	Off     bool   `json:"off,omitempty"`
	Created int64  `json:"created"`
}

type Chunk struct {
	ID     string `json:"id"`
	Size   int64  `json:"size"`   // rozmiar jawny
	Sealed int64  `json:"sealed"` // rozmiar u providera
	Sum    string `json:"sum"`    // sha256 postaci zapisanej
}

type Version struct {
	Bucket string            `json:"b"`
	Key    string            `json:"o"`
	Size   int64             `json:"size"`
	ETag   string            `json:"etag"`
	CType  string            `json:"ct,omitempty"`
	Meta   map[string]string `json:"meta,omitempty"`
	MTime  int64             `json:"mt"`
	DEK    []byte            `json:"dek,omitempty"` // zapieczętowany kluczem bucketu
	Chunks []Chunk           `json:"c,omitempty"`
	Tomb   bool              `json:"tomb,omitempty"`
	Purged bool              `json:"purged,omitempty"`
}

type Place struct {
	Blob string `json:"blob"`
	Off  int64  `json:"off,omitempty"`
	Len  int64  `json:"len"`
	RID  string `json:"rid,omitempty"`
	Pack int64  `json:"pack,omitempty"` // rozmiar całej paczki, jeśli to paczka
}

func PlaceKey(chunk, provider string) string { return chunk + "/" + provider }

func applyPlace(t *sql.Tx, r Rec) error {
	c, p := r.Key[:32], r.Key[33:]
	if r.Del {
		_, err := t.Exec(`DELETE FROM places WHERE chunk=? AND provider=?`, c, p)
		return err
	}
	var d Place
	if err := json.Unmarshal(r.Doc, &d); err != nil {
		return err
	}
	_, err := t.Exec(`INSERT INTO places VALUES(?,?,?,?) ON CONFLICT(chunk,provider) DO UPDATE SET size=excluded.size,doc=excluded.doc`, c, p, d.Len, []byte(r.Doc))
	return err
}

func applyVersion(t *sql.Tx, r Rec) error {
	var v Version
	if r.Del {
		return nil
	}
	if err := json.Unmarshal(r.Doc, &v); err != nil {
		return err
	}
	if v.Purged {
		if _, err := t.Exec(`DELETE FROM versions WHERE vid=?`, r.Key); err != nil {
			return err
		}
		if _, err := t.Exec(`DELETE FROM chunks WHERE vid=?`, r.Key); err != nil {
			return err
		}
	} else {
		// Czas wersji to jej mtime (ustalany przez HLC autora), więc późniejsza
		// poprawka rekordu nie zmienia kolejności wersji.
		if _, err := t.Exec(`INSERT OR REPLACE INTO versions VALUES(?,?,?,?,?,?,?,?)`,
			r.Key, v.Bucket, v.Key, v.MTime, v.Size, v.ETag, HLCTime(v.MTime).UnixMilli(), v.Tomb); err != nil {
			return err
		}
		for _, c := range v.Chunks {
			if _, err := t.Exec(`INSERT OR IGNORE INTO chunks VALUES(?,?,?,?)`, c.ID, r.Key, v.Bucket, c.Sealed); err != nil {
				return err
			}
		}
	}
	if _, err := t.Exec(`DELETE FROM objects WHERE bucket=? AND key=?`, v.Bucket, v.Key); err != nil {
		return err
	}
	_, err := t.Exec(`INSERT INTO objects SELECT bucket,key,vid,size,etag,mtime,tomb FROM versions
		WHERE bucket=? AND key=? ORDER BY hlc DESC, vid DESC LIMIT 1`, v.Bucket, v.Key)
	return err
}

// Now zwraca kolejny znacznik HLC (używany jako czas wersji).
func (s *Store) Now() int64 { s.mu.Lock(); defer s.mu.Unlock(); return s.tick() }

type ObjInfo struct {
	Key, VID, ETag string
	Size           int64
	MTime          time.Time
	Tomb           bool
}

// Head zwraca bieżącą wersję klucza; usunięty obiekt daje ErrNotFound.
func (s *Store) Head(bucket, key string) (string, *Version, error) {
	var vid string
	var tomb bool
	err := s.DB.QueryRow(`SELECT vid,tomb FROM objects WHERE bucket=? AND key=?`, bucket, key).Scan(&vid, &tomb)
	if err == sql.ErrNoRows || (err == nil && tomb) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, err
	}
	v := &Version{}
	return vid, v, s.Get(KVersion, vid, v)
}

// ListAfter zwraca żywe obiekty z kluczem > after i podanym prefiksem.
func (s *Store) ListAfter(bucket, prefix, after string, limit int) ([]ObjInfo, error) {
	q := `SELECT key,vid,size,etag,mtime FROM objects WHERE bucket=? AND tomb=0 AND key>? AND key>=?`
	args := []any{bucket, after, prefix}
	if end := PrefixEnd(prefix); end != "" {
		q += ` AND key<CAST(? AS TEXT)`
		args = append(args, []byte(end))
	}
	rows, err := s.DB.Query(q+` ORDER BY key LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ObjInfo
	for rows.Next() {
		var o ObjInfo
		var mt int64
		if err := rows.Scan(&o.Key, &o.VID, &o.Size, &o.ETag, &mt); err != nil {
			return nil, err
		}
		o.MTime = time.UnixMilli(mt)
		out = append(out, o)
	}
	return out, rows.Err()
}

// PrefixEnd zwraca najmniejszy ciąg większy od wszystkich z danym prefiksem.
func PrefixEnd(p string) string {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}

// Named ustala nazwę przy starcie: nadana w panelu zostaje, dopóki ktoś nie
// zmieni nazwy w pliku ustawień.
func (n Node) Named(old Node) Node {
	if old.Conf != "" && old.Conf == n.Name && old.Name != "" {
		n.Name, n.Conf = old.Name, old.Conf
	}
	return n
}
