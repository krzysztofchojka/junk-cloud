package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Dołączyć można przez port panelu i przez publiczny adres serwera, na którym
// panel jest pod /-/panel/, także bez wspólnej strony na Cloudflare.
func TestAskJoin(t *testing.T) {
	for _, path := range []string{"/api/join", "/-/panel/api/join"} {
		answer, code := `{"tokens":["jc1.x"],"site":"https://cloud.example.com"}`, 200
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.Error(w, "<Error/>", 403)
				return
			}
			w.WriteHeader(code)
			w.Write([]byte(answer))
		}))
		defer s.Close()
		r, err := askJoin(panels(s.URL), nil)
		if err != nil || len(r.Tokens) != 1 {
			t.Fatal(path, err, r)
		}
		answer, code = `{"error":"włącz 2FA"}`, 400
		if _, err := askJoin(panels(s.URL), nil); err == nil || !strings.Contains(err.Error(), "2FA") {
			t.Fatal(path, "zgubiony błąd panelu:", err)
		}
	}
}
