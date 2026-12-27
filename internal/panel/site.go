package panel

import "path"

// Site zwraca pliki strony panelu do wystawienia poza serwerami. seed to lista
// serwerów, od której strona zaczyna; host to jej domena.
func Site(seed []byte, host string, docs map[string][]byte) map[string][]byte {
	files, _ := pages(seed)
	files["docs/index.html"] = files["docs.html"]
	for _, n := range []string{"docs.html", "setup.html", "setup.js", "guest.html", "guest.js"} { // kreator instalacji działa tylko na serwerze
		delete(files, n)
	}
	for n, b := range docs {
		files[path.Join("docs", n)] = b
	}
	// Strona łączy się tylko z serwerami w poddomenach swojej domeny.
	files["_headers"] = []byte(`/*
  Content-Security-Policy: ` + csp("https://*."+host+":*") + `
  X-Content-Type-Options: nosniff
  Referrer-Policy: no-referrer
  X-Frame-Options: DENY
`)
	return files
}

func csp(connect string) string {
	s := "default-src 'self'; img-src 'self' data: blob: " + connect + "; media-src 'self' " + connect + "; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	if connect != "" {
		s += "; connect-src 'self' " + connect
	}
	return s
}
