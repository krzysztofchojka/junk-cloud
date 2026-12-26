#!/bin/sh
# Podpisuje pliki wydania. Użycie: sign.sh FOLDER WERSJA KLUCZ.pem KLUCZ_PUBLICZNY.pem
# Serwery instalują przez panel tylko to, co podpisał ten klucz.
set -eu
key=$(realpath "$3"); pub=$(realpath "$4"); cd "$1"
echo "$2" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+' || { echo "Zła wersja: $2"; exit 1; }
{
  printf '{"version":"%s","files":{' "$2"
  c=
  for f in junk-cloud-*.tar.gz; do
    printf '%s"%s":"%s"' "$c" "$f" "$(sha256sum "$f" | cut -d' ' -f1)"; c=,
  done
  printf '}}\n'
} > RELEASE.json
t=$(mktemp); trap 'rm -f "$t"' EXIT
{ printf 'junk-cloud release\n'; cat RELEASE.json; } > "$t"
openssl pkeyutl -sign -rawin -inkey "$key" -in "$t" -out RELEASE.sig
openssl pkeyutl -verify -rawin -pubin -inkey "$pub" -in "$t" -sigfile RELEASE.sig ||
  { rm -f RELEASE.sig; echo "Klucz prywatny nie pasuje do klucza z repozytorium."; exit 1; }
