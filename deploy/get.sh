#!/bin/sh
# Pobiera najnowsze wydanie junk-cloud, sprawdza sumę SHA-256 i uruchamia instalator.
#   Linux:  curl -fsSL ADRES/get.sh | sudo sh               kreator nowego serwera
#           curl -fsSL ADRES/get.sh | sudo sh -s update     nowa wersja programu
#   macOS:  curl -fsSL ADRES/get.sh | sh                    do testów, bez usługi
# Zmienne: GITHUB_TOKEN (prywatne repozytorium), JC_VERSION (np. v0.8.0).
# Pobrane pliki zostają w katalogu tymczasowym, który system czyści sam.
set -eu

die() { echo "Błąd: $*" >&2; exit 1; }

# Token idzie przez stdin, żeby nie było go widać na liście procesów.
fetch() { # adres, plik, typ
  if [ -n "${GITHUB_TOKEN:-}" ]; then
    printf 'header = "Authorization: Bearer %s"\n' "$GITHUB_TOKEN" | curl -fsSL --retry 3 -K - -H "Accept: $3" -o "$2" "$1"
  else
    curl -fsSL --retry 3 -o "$2" "$1"
  fi
}

asset() { # nazwa pliku z wydania
  if [ -z "${GITHUB_TOKEN:-}" ]; then
    if [ -n "$ver" ]; then u="$web/$repo/releases/download/$ver/$1"; else u="$web/$repo/releases/latest/download/$1"; fi
  else
    if [ -n "$ver" ]; then r="tags/$ver"; else r=latest; fi
    [ -f release.json ] || fetch "$api/repos/$repo/releases/$r" release.json application/vnd.github+json ||
      die "GitHub nie pokazał wydania. Sprawdź token: dostęp do $repo, Contents: Read-only."
    u=$(tr ',{' '\n\n' < release.json | awk -v n="$1" '
      /"url": *"[^"]*\/releases\/assets\/[0-9]+"/ { u = $0; sub(/.*"url": *"/, "", u); sub(/".*/, "", u) }
      /"name": *"[^"]*"/ { x = $0; sub(/.*"name": *"/, "", x); sub(/".*/, "", x); if (x == n && u != "" && !done) { print u; done = 1 } }')
    [ -n "$u" ] || die "W wydaniu nie ma pliku $1."
  fi
  fetch "$u" "$1" application/octet-stream ||
    die "Nie udało się pobrać $1. Jeśli repozytorium jest prywatne, podaj GITHUB_TOKEN."
}

main() {
  repo=${JC_REPO:-krzysztofchojka/junk-cloud}; ver=${JC_VERSION:-}
  web=${JC_WEB:-https://github.com}; api=${JC_API:-https://api.github.com}
  command -v curl >/dev/null || die "Brak programu curl."
  case "$(uname -m)" in
    x86_64|amd64) arch=amd64;; aarch64|arm64) arch=arm64;; *) die "Nieobsługiwany procesor: $(uname -m)";;
  esac
  case "$(uname -s)" in
    Linux) os=linux; [ "$(id -u)" = 0 ] || die "Uruchom przez sudo."
      command -v systemctl >/dev/null || die "Potrzebny jest systemd.";;
    Darwin) os=darwin; [ "$(id -u)" != 0 ] || die "Na macOS uruchom bez sudo.";;
    *) die "Obsługiwane są Linux i macOS.";;
  esac
  f=junk-cloud-$os-$arch.tar.gz
  cd "$(mktemp -d)"
  echo "Pobieram $f…"
  asset "$f"; asset SHA256SUMS
  want=$(awk -v f="$f" '$2 == f { print $1 }' SHA256SUMS)
  if command -v sha256sum >/dev/null; then got=$(sha256sum "$f"); else got=$(shasum -a 256 "$f"); fi
  [ -n "$want" ] && [ "$want" = "${got%% *}" ] || die "Suma kontrolna się nie zgadza, nic nie zainstalowano."
  mkdir x; tar -xzof "$f" -C x; cd x
  unset GITHUB_TOKEN
  if [ $os = darwin ]; then run=./mac.sh; else run=./install.sh; fi
  # Przy "curl | sh" stdin to ten skrypt, a instalator może o coś zapytać.
  if (: </dev/tty) 2>/dev/null; then exec $run "$@" </dev/tty; else exec $run "$@"; fi
}

main "$@"
