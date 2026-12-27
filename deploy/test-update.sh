#!/bin/bash
# Próba zdalnej aktualizacji na prawdziwym systemd: właściciel aktualizuje
# skarbiec znajomego, wadliwe wydanie samo się wycofuje, a paczki bez podpisu
# nie wchodzą. Instaluje junk-cloud, więc tylko na jednorazowej maszynie.
#   test-update.sh build FOLDER    wydania 0.90.1–0.90.3 z kluczem tylko do testu
#   sudo test-update.sh run FOLDER
set -euo pipefail
cd "$(dirname "$0")/.."
D=$(realpath -m "$2")
case "$(uname -m)" in x86_64) a=amd64;; *) a=arm64;; esac
f=junk-cloud-linux-$a

if [ "$1" = build ]; then
  mkdir -p "$D/www/latest/download"; P=$D/klucz.pem
  openssl genpkey -algorithm ed25519 -out "$P"; openssl pkey -in "$P" -pubout -out "$D/pub.pem"
  mkdir -p "$D/stub"
  cat > "$D/stub/main.go" <<'GO'
package main

import "os"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		println2("0.90.3")
		return
	}
	os.Exit(1)
}

func println2(s string) { os.Stdout.WriteString(s + "\n") }
GO
  for v in 0.90.1 0.90.2 0.90.3; do
    r=$D/www/download/v$v; mkdir -p "$r" "$D/$v"
    if [ $v = 0.90.3 ]; then CGO_ENABLED=0 go build -o "$D/$v/$f" "$D/stub/main.go"
    else CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$v -X junkcloud/internal/update.pub=$(base64 -w0 "$D/pub.pem") -X junkcloud/internal/update.base=http://127.0.0.1:8900" -o "$D/$v/$f" .; fi
    cp deploy/install.sh deploy/junk-cloud*.service deploy/junk-cloud*.path "$D/$v/"
    tar -czf "$r/$f.tar.gz" -C "$D/$v" .
    deploy/sign.sh "$r" $v "$P" "$D/pub.pem"
  done
  exit
fi

[ ! -e /usr/local/bin/junk-cloud ] || { echo "Tu jest już junk-cloud, nie ruszam."; exit 1; }
O=$D/owner; mkdir "$O"; C=(curl -fsS -m 30 -b "$O/c" -c "$O/c" -H 'X-JC: 1')
pids=(); trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT
die() { echo "BŁĄD: $*"; tail -5 "$O/log" || true; journalctl -u junk-cloud -u junk-cloud-update --no-pager | tail -40; exit 1; }
api() { "${C[@]}" -d "$2" "http://127.0.0.1:17772/api/$1"; }
q() { "${C[@]}" http://127.0.0.1:17772/api/state 2>/dev/null | python3 -c "import json,sys; S=json.load(sys.stdin); print($1)" 2>/dev/null || true; }
wait_for() { for _ in $(seq "$3"); do [ "$(q "$2")" = True ] && { echo "ok: $1"; return; }; sleep 1; done; die "$1"; }
publish() { cp "$D/www/download/v$1"/RELEASE.* "$D/www/latest/download/"; sleep 5; api update/check '{"Force":true}'; echo; }
G="S['guests'][0]['status']"; N="S['nodes'][0]['status']"

(cd "$D/www" && exec python3 -m http.server 8900 --bind 127.0.0.1) >/dev/null 2>&1 & pids+=($!)
cp "$D/0.90.1/$f" "$O/jc"
pass=$("$O/jc" init -name dom -config "$O/c.toml" -data "$O/data" | awk '/^Hasło:/{print $2}')
sed -i 's/127.0.0.1:777/127.0.0.1:1777/g; /^\[cluster\]/,$ s/^listen = ""  /listen = "127.0.0.1:17773"  /; s/^advertise = \[\]/advertise = ["127.0.0.1:17773"]/' "$O/c.toml"
"$O/jc" run -config "$O/c.toml" >"$O/log" 2>&1 & pids+=($!)
for _ in $(seq 40); do api login "{\"User\":\"admin\",\"Pass\":\"$pass\"}" >/dev/null 2>&1 && break; sleep .5; done
tok=$(api guest/invite '{"Name":"kolega"}' | python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])')

# Znajomy instaluje według instrukcji: install.sh i kreator w przeglądarce.
"$D/0.90.1/install.sh" >"$O/setup" 2>&1 & pids+=($!)
for _ in $(seq 40); do k=$(sed -n 's/.*127.0.0.1:7770\/?k=//p' "$O/setup" | head -1); [ -n "$k" ] && break; sleep .5; done
curl -fsSk -b "jc_setup=$k" -H 'X-JC: 1' -d "{\"Mode\":\"guest\",\"Name\":\"komp\",\"Token\":\"$tok\",\"Path\":\"/var/lib/junk-cloud/skarbiec\",\"Quota\":5000000000,\"Pass\":\"dlugie-haslo-1\"}" https://127.0.0.1:7770/setup/net || die kreator
echo; wait_for "skarbiec 0.90.1 działa i przyjmuje aktualizacje" "$G['version']=='0.90.1' and $G['platform']=='linux-$a'" 40

publish 0.90.2
gid=$(q "S['guests'][0]['id']"); me=$(q "S['nodes'][0]['id']")
api update/start "{\"ID\":\"$gid\"}"; echo
wait_for "skarbiec zaktualizowany z panelu właściciela" "$G['version']=='0.90.2'" 60
wait_for "dysk znowu online" "S['providers'][0]['status']['state']=='online'" 40
sleep 7; [ "$(systemctl show -p Result --value junk-cloud-update)" = success ] || die "jednostka aktualizacji"
[ ! -e /var/lib/junk-cloud/updates/apply ] && [ ! -e /var/lib/junk-cloud/updates/wydania ] || die "paczka została u znajomego"
echo "ok: paczka nie została u znajomego"
api update/start "{\"ID\":\"$me\"}"; echo
wait_for "serwer bez systemd podmienił sam siebie" "$N['version']=='0.90.2'" 30

# Przejęte konto usługi próbuje oszukać instalatora działającego jako root.
u=/var/lib/junk-cloud/updates; sum=$(sha256sum /usr/local/bin/junk-cloud)
as() { setpriv --reuid=junkcloud --regid=junkcloud --init-groups "$@"; }
head -c 100000 /dev/urandom > "$O/zlo"; chmod 644 "$O/zlo"
printf '{"release":"e30=","sig":"AAAA"}\n' | as tee $u/apply >/dev/null; sleep 2
as rm -f $u/apply; as ln -s /etc/shadow $u/apply; sleep 2
as rm -f $u/apply; as mkfifo $u/apply; sleep 2; as rm -f $u/apply; sleep 2
{ python3 -c "
import json,base64,sys
r='$D/www/download/v0.90.1/'
print(json.dumps({'release':base64.b64encode(open(r+'RELEASE.json','rb').read()).decode(),'sig':base64.b64encode(open(r+'RELEASE.sig','rb').read()).decode()}))"; cat "$D/www/download/v0.90.1/$f.tar.gz"; } | as tee $u/apply >/dev/null; sleep 3
as rm -f $u/apply
[ "$sum" = "$(sha256sum /usr/local/bin/junk-cloud)" ] || die "podmieniony program"
log=$(journalctl -u junk-cloud-update --no-pager)
[[ $log == *"podpis wydania się nie zgadza"* && $log == *"nie jest nowsza"* ]] || die "instalator nie sprawdził paczek"
as sh -c 'echo x >> /usr/local/bin/junk-cloud || echo x > /etc/systemd/system/junk-cloud.service' 2>/dev/null && die "usługa może zmienić program"
echo "ok: bez podpisu, starsza wersja, dowiązanie i potok odrzucone"

publish 0.90.3
api update/start "{\"ID\":\"$gid\"}"; echo
wait_for "wadliwe wydanie wycofane, właściciel widzi powód" "$G['version']=='0.90.2' and $G.get('fault','').startswith('0.90.3')" 90
q "$G['fault']"
wait_for "dysk online po wycofaniu" "S['providers'][0]['status']['state']=='online'" 40
echo GOTOWE
