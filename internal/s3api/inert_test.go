package s3api

import "testing"

func TestInert(t *testing.T) {
	for ct, want := range map[string]bool{
		"image/jpeg": true, "video/mp4": true, "text/plain; charset=utf-8": true, "application/pdf": true, "binary/octet-stream": true,
		"text/html": false, "TEXT/HTML": false, "image/svg+xml": false, "text/xsl": false, "application/xhtml+xml": false, "text/javascript": false,
		"image/png, text/html": false, "image/png,text/html": false, "image/png;x=\",text/html\"": false, "multipart/x-mixed-replace": false, "": false, "x": false, "image/": false,
	} {
		if inert(ct) != want {
			t.Errorf("%q: %v", ct, !want)
		}
	}
}
