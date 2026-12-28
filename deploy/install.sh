#!/bin/sh
# Użycie: sudo ./install.sh                kreator w przeglądarce (najprościej)
#         sudo ./install.sh init NAZWA    pierwszy serwer, w terminalu
#         sudo ./install.sh join NAZWA    kolejny serwer (zapyta o adres panelu i konto albo o token)
#                                   opcjonalnie: -listen IP dodaje adres usług
#         sudo ./install.sh recover NAZWA /PEŁNA/ŚCIEŻKA.jckit
#                                   cała sieć z zestawu ratunkowego (zapyta o jego hasło)
#         sudo ./install.sh update        sama nowa wersja programu
set -eu
cd "$(dirname "$0")"
[ "$(id -u)" = 0 ] || { echo "Uruchom przez sudo."; exit 1; }
case "$(uname -m)" in
  x86_64) a=amd64;; aarch64|arm64) a=arm64;; *) echo "Nieobsługiwany procesor: $(uname -m)"; exit 1;;
esac
bin="junk-cloud-linux-$a"
[ -f "$bin" ] || { echo "Brak pliku $bin obok instalatora."; exit 1; }
cmd="${1:-setup}"; name="${2:-}"
[ $# -gt 2 ] && shift 2 || set --
case "$cmd" in
  init|join) [ -n "$name" ] || { echo "Podaj nazwę serwera."; exit 1; };;
  recover) case "${1:-}" in /*) [ -f "$1" ];; *) false;; esac || { echo "Podaj nazwę serwera i pełną ścieżkę do pliku .jckit."; exit 1; };;
  update|setup) ;;
  *) sed -n 2,8p "$0"; exit 1;;
esac
data=/var/lib/junk-cloud
as() { setpriv --reuid=junkcloud --regid=junkcloud --init-groups "$@"; }
new() {
  if ! cmp -s "$bin" /usr/local/bin/junk-cloud; then
    install -m 755 "$bin" /usr/local/bin/junk-cloud.new
    mv /usr/local/bin/junk-cloud.new /usr/local/bin/junk-cloud
  fi
  # Druga jednostka instaluje aktualizacje uruchomione z panelu, tylko podpisane.
  install -m 644 junk-cloud.service junk-cloud-update.service junk-cloud-update.path /etc/systemd/system/
  systemctl daemon-reload
  systemctl enable junk-cloud-update.path >/dev/null 2>&1
  systemctl restart junk-cloud-update.path
}
id junkcloud >/dev/null 2>&1 || useradd --system --home-dir $data --shell /usr/sbin/nologin junkcloud
[ "$cmd" = update ] || install -d -m 700 -o junkcloud -g junkcloud /etc/junk-cloud $data
if [ "$cmd" = setup ]; then
  # Działający serwer zostaje przy swojej wersji: kreator tylko otwiera jego panel.
  [ -f $data/secret.json ] && old=1 || { old=; new; }
  as /usr/local/bin/junk-cloud setup -config /etc/junk-cloud/config.toml -data $data &
  pid=$!
  trap 'kill $pid 2>/dev/null; exit 130' INT TERM
  if [ -z "$old" ]; then
    while [ ! -f $data/secret.json ]; do
      kill -0 $pid 2>/dev/null || { wait $pid || exit 1; exit 0; }
      sleep 1
    done
    systemctl enable junk-cloud >/dev/null 2>&1
    systemctl restart junk-cloud
  fi
  wait $pid
  exit
fi
new
if [ "$cmd" = recover ]; then # usługa nie ma dostępu do folderów domowych
  trap 'rm -f $data/kit' EXIT
  install -m 600 -o junkcloud -g junkcloud "$1" $data/kit
  set -- -kit $data/kit
fi
[ "$cmd" = update ] || as /usr/local/bin/junk-cloud "$cmd" -name "$name" -config /etc/junk-cloud/config.toml -data $data "$@"
systemctl enable junk-cloud >/dev/null 2>&1
systemctl restart junk-cloud
rm -f $data/kit
echo "Gotowe. Ustawienia: /etc/junk-cloud/config.toml, log: journalctl -u junk-cloud"
