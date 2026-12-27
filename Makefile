GO ?= $(shell command -v go || echo $(HOME)/sdk/go/bin/go)
VERSION ?= 1.1.0
# LDX: dodatkowe -X, np. własny klucz i adres wydań w forku (internal/update).
LDX ?=
LD = -s -w -X main.version=$(VERSION) $(LDX)
UNITS = deploy/install.sh deploy/junk-cloud.service deploy/junk-cloud-update.service deploy/junk-cloud-update.path

.PHONY: build release packages site site-deploy test test-live
build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LD)' -o dist/junk-cloud .

release:
	for a in amd64 arm64; do CGO_ENABLED=0 GOARCH=$$a $(GO) build -trimpath -ldflags '$(LD)' -o dist/junk-cloud-linux-$$a . & done; wait
	cp $(UNITS) dist/

# Pliki wydania: linux i macOS, amd64 i arm64. Buduje je GitHub po wypchnięciu tagu.
packages: package-linux-amd64 package-linux-arm64 package-darwin-amd64 package-darwin-arm64
	cp deploy/get.sh dist/packages/
	cd dist/packages && sha256sum *.tar.gz > SHA256SUMS

package-%:
	mkdir -p dist/stage/$* dist/packages
	CGO_ENABLED=0 GOOS=$(word 1,$(subst -, ,$*)) GOARCH=$(word 2,$(subst -, ,$*)) $(GO) build -trimpath -ldflags '$(LD)' -o dist/stage/$*/junk-cloud-$* .
	cp $(if $(findstring linux,$*),$(UNITS),deploy/mac.sh) dist/stage/$*/
	tar -czf dist/packages/junk-cloud-$*.tar.gz -C dist/stage/$* .

# Strona panelu dla Cloudflare. FROM to adres S3 dowolnego działającego serwera.
FROM ?= http://127.0.0.1:7771
site: build
	dist/junk-cloud site -from $(FROM) -out dist/site

# Wymaga Node 22+ i CLOUDFLARE_API_TOKEN (w środowisku albo w .env).
site-deploy: site
	@t=$${CLOUDFLARE_API_TOKEN:-$$(sed -n 's/^CLOUDFLARE_API_TOKEN=//p' .env 2>/dev/null)}; \
	[ -n "$$t" ] || { echo 'Brak CLOUDFLARE_API_TOKEN w .env'; exit 1; }; \
	cd dist/site && CLOUDFLARE_API_TOKEN="$$t" npx --yes wrangler@4 deploy

test:
	$(GO) vet ./... && $(GO) test -race ./...

# Używa kont z .env; pisze tylko w folderze i buckecie testowym.
test-live:
	JC_LIVE=1 $(GO) test -count=1 -v ./internal/provider
