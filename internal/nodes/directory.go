package nodes

import (
	"net/url"
	"slices"
	"sort"
	"strings"

	"junkcloud/internal/store"
)

// PanelPath: panel i jego API na porcie S3, gdy node ma ustawione [panel] site.
const PanelPath = "/-/panel/"

// DAVPath: WebDAV na porcie S3, żeby z internetu wystarczył port 443.
const DAVPath = "/-/dav"

// PublicS3 zwraca adres S3 osiągalny z internetu przez HTTPS albo "".
func PublicS3(n store.Node, a store.Addr) string {
	s := a.S3
	if s == "" {
		s = n.S3URL
	}
	s = strings.TrimRight(s, "/")
	if u, err := url.Parse(s); err != nil || u.Scheme != "https" || Scope(u.Hostname()) != Public {
		return ""
	}
	return s
}

// API zwraca publiczny adres panelu tego node'a albo "".
func API(n store.Node, a store.Addr) string {
	if s := PublicS3(n, a); s != "" && n.Svc.Site != "" {
		return s + PanelPath
	}
	return ""
}

// Entry to wpis publicznej listy serwerów. Tylko adresy z internetu: listę
// może pobrać każdy, więc nie zdradza sieci VPN ani portów.
type Entry struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Location string `json:"location,omitempty"`
	Online   bool   `json:"online"`
	S3       string `json:"s3"`
	API      string `json:"api,omitempty"` // adres panelu; zapytania pod api/
	WebDAV   string `json:"webdav,omitempty"`
	SFTP     string `json:"sftp,omitempty"`
}

type Directory struct {
	Site    string   `json:"site"`
	Nodes   []Entry  `json:"nodes"`
	Revoked []string `json:"revoked"` // odłączone: usuń je z zapamiętanej listy
}

func first(l []URL) string {
	if len(l) == 0 {
		return ""
	}
	return l[0].URL
}

// List układa publiczną listę serwerów sieci.
func List(s *store.Store, online []string, site string) (d Directory, err error) {
	d = Directory{Site: site, Nodes: []Entry{}, Revoked: []string{}}
	ns, err := store.All[store.Node](s, store.KNode)
	if err != nil {
		return d, err
	}
	as, err := store.All[store.Addr](s, store.KAddr)
	if err != nil {
		return d, err
	}
	for id, n := range ns {
		a := as[id]
		if n.Revoked {
			d.Revoked = append(d.Revoked, id)
			continue
		}
		s3 := PublicS3(n, a)
		if s3 == "" {
			continue
		}
		pub := func(u string) string {
			if p, err := url.Parse(u); err != nil || p.Hostname() == "" || Scope(p.Hostname()) != Public {
				return ""
			}
			return u
		}
		d.Nodes = append(d.Nodes, Entry{ID: id, Name: n.Name, Location: n.Location, Online: id == s.Node || slices.Contains(online, id),
			S3: s3, API: API(n, a), WebDAV: pub(a.DAV), SFTP: pub(first(URLs(n, a)["sftp"]))})
	}
	sort.Slice(d.Nodes, func(i, j int) bool { return d.Nodes[i].Name < d.Nodes[j].Name })
	sort.Strings(d.Revoked)
	return d, nil
}
