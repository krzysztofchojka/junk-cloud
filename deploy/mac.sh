#!/bin/sh
# junk-cloud na macOS, do testów: działa, dopóki otwarte jest okno terminala.
# Wszystko leży w ~/.junk-cloud. Kolejny start: ~/.junk-cloud/start
set -eu
cd "$(dirname "$0")"
d=${JC_HOME:-$HOME/.junk-cloud}
case "$(uname -m)" in x86_64) a=amd64;; *) a=arm64;; esac
umask 077
mkdir -p "$d"
for bin in junk-cloud-*-$a; do
  [ -f "$bin" ] || continue
  install -m 755 "$bin" "$d/junk-cloud.new"; mv "$d/junk-cloud.new" "$d/junk-cloud"
  install -m 755 mac.sh "$d/start"
done
[ "${1:-}" != update ] || { echo "Zaktualizowano. Uruchom: $d/start"; exit; }
pid=
trap '[ -z "$pid" ] || kill $pid 2>/dev/null || true' EXIT
trap 'exit 130' INT TERM
if [ ! -f "$d/data/secret.json" ]; then
  # Kreator zostaje w tle: po założeniu serwera pokazuje przez siebie panel.
  "$d/junk-cloud" setup -config "$d/config.toml" -data "$d/data" & pid=$!
  while [ ! -f "$d/data/secret.json" ]; do
    kill -0 $pid 2>/dev/null || exit 1
    sleep 1
  done
  sleep 1
fi
echo "Panel: http://127.0.0.1:7772   Zatrzymanie: Ctrl+C   Kolejny start: $d/start"
"$d/junk-cloud" run -config "$d/config.toml"
