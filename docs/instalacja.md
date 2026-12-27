# Nowy serwer od zera

Od pustego systemu do działającego serwera w sieci junk-cloud. VPN nie jest potrzebny. Planujesz kilka serwerów? Zacznij od [poradnika](poradnik.md).

## 1. Przygotuj

- **System:** Ubuntu 22.04 lub nowszy albo Debian 12 lub nowszy, x86-64 lub ARM64. Inny Linux z systemd też powinien działać.
- **Miejsce:** 10 GB na cache (zmienisz to w ustawieniach) i trochę na bazę.
- **Dostęp:** konto z `sudo`, a gdy dołączasz do istniejącej sieci, także konto administratora panelu z włączonym 2FA.
- **Serwer publiczny:** otwarty port **443 TCP** w zaporze systemu i u dostawcy (w Oracle: Security List). Za NAT-em nie otwierasz nic.

Gdy na serwerze działa `ufw`: `sudo ufw allow 443/tcp`.

## 2. Pobierz i uruchom

```sh
curl -fsSL https://github.com/krzysztofchojka/junk-cloud/releases/latest/download/get.sh | sudo sh
```

### Prywatna kopia repozytorium

Raz utwórz token: GitHub → Settings → Developer settings → Personal access tokens → **Fine-grained tokens** → Generate new token. Repository access: tylko `junk-cloud`. Permissions → Repository permissions → **Contents: Read-only**. Potem na serwerze:

```sh
read -rsp 'Token GitHub: ' GITHUB_TOKEN; echo; export GITHUB_TOKEN
curl -fsSL -H "Authorization: Bearer $GITHUB_TOKEN" -H 'Accept: application/vnd.github.raw' \
  https://api.github.com/repos/krzysztofchojka/junk-cloud/contents/deploy/get.sh \
  | sudo --preserve-env=GITHUB_TOKEN sh
```

Skrypt wybiera plik dla procesora, sprawdza sumę SHA-256 i uruchamia instalator. Brak `curl`? `sudo apt update && sudo apt install -y curl`.

## 3. Otwórz kreator

Instalator wypisze adresy z jednorazowym kodem:

```
Otwórz w przeglądarce jeden z adresów:
  https://192.168.1.10:7770/?k=…
  https://127.0.0.1:7770/?k=…
```

Przeglądarka ostrzeże o certyfikacie, bo jest tymczasowy. Jeśli strona się nie otwiera (zwykle na VPS), nie otwieraj portu 7770. Uruchom na swoim komputerze tunel i wejdź na adres z `127.0.0.1`:

```sh
ssh -L 7770:127.0.0.1:7770 UZYTKOWNIK@ADRES-SERWERA
```

Zostaw okno z instalatorem otwarte do końca kreatora.

## 4. Przejdź kreator

| Krok | Co wybrać |
|---|---|
| Sieć | **Udostępnij dysk znajomemu**: masz zaproszenie do skarbca ([opis](znajomi.md)). **Dołącz do istniejącej**: domena sieci lub adres serwera (np. `https://cloud.example.com`), konto, hasło i kod 2FA. **Załóż nową**: tylko dla pierwszego serwera, z domeną sieci |
| Rola | **Publiczny serwer**, gdy ma publiczne IP lub przekierowany port 443. **Tylko dyski**, gdy stoi za NAT-em; wtedy kroki do „Dyski” znikają. To nadal pełny serwer z kluczami, więc tylko na własnym komputerze |
| Domena | krótka nazwa, np. `abc0`. Z tokenem Cloudflare rekord doda się sam |
| HTTPS | **junk-cloud sam**, gdy port 443 jest wolny. **Mam już proxy**, gdy działa tam nginx lub Nginx Proxy Manager; dostaniesz gotowe ustawienia |
| Sprawdzenie | inny serwer sprawdza domenę i porty z zewnątrz |
| Dyski | dodaj foldery i dyski podłączone do tego komputera; sieciowe pobrały się same |
| Gotowe | włącz 2FA i pobierz zestaw ratunkowy, jeśli kreator o to prosi |

Folder na dysk musi należeć do usługi: `sudo chown junkcloud: /mnt/macierz`. Dysk zacznie być używany po dodaniu do bucketu (Buckety → Zmień).

## 5. Sprawdź

```sh
systemctl status junk-cloud
curl https://abc0.cloud.example.com/-/ping     # serwer publiczny
```

W panelu (Serwery) nowy serwer powinien być „online”.

## Później

| Co | Jak |
|---|---|
| Aktualizacja | panel → Serwery → **Aktualizuj** albo **Zaktualizuj wszystko** |
| Aktualizacja ręczna | komenda z punktu 2 z `sh -s update` zamiast `sh` na końcu |
| Konkretna wersja | `… \| sudo JC_VERSION=v0.8.0 sh -s update` |
| Nazwa serwera | panel → Serwery → **Zmień nazwę**; działa od razu, bez restartu |
| Powrót do kreatora | panel → Serwery → Kreator serwera |
| Log | `journalctl -u junk-cloud -f` |
| Ustawienia | `/etc/junk-cloud/config.toml`, potem `sudo systemctl restart junk-cloud` |
| Dane i klucze | `/var/lib/junk-cloud` |

### Aktualizacje z panelu

Zakładka Serwery pokazuje wersję każdego serwera i skarbca. Gdy jest nowsza, administrator dostaje przycisk. Serwer znika na kilka do kilkunastu sekund, a **Zaktualizuj wszystko** robi to po kolei i zatrzymuje się przy pierwszym błędzie.

- Paczkę pobiera z GitHuba serwer, z którego panelu klikasz, i to on wysyła ją pozostałym. Zostaje w jego `/var/lib/junk-cloud/updates`.
- Każdy komputer sam sprawdza **podpis wydania** i przyjmuje tylko nowszą wersję. Przejęty serwer nie zainstaluje więc innym własnego programu.
- Gdy nowa wersja nie wstanie, wraca poprzednia, a powód widać w panelu. Szczegóły: `journalctl -u junk-cloud-update`.
- Wersje starsze niż 0.8.0 trzeba raz zaktualizować ręcznie.
- Na macOS program podmienia się sam, ale bez automatycznego powrotu. Poprzedni leży obok jako `junk-cloud.old`.
- Wspólnej strony na Cloudflare to nie obejmuje: po aktualizacji serwerów wgraj ją ponownie.

## macOS (do testów)

Te same komendy co w punkcie 2, ale **bez `sudo`**: na końcu `| sh`. Działa na Apple Silicon i Intelu. Bez kreatora domen i portów wystarczy „Załóż nową sieć” i pominięcie kolejnych kroków.

- Program działa, dopóki otwarte jest okno terminala. Kończysz przez Ctrl+C, a wracasz przez `~/.junk-cloud/start`.
- Wszystko leży w `~/.junk-cloud`. Panel: `http://127.0.0.1:7772`, S3: `http://127.0.0.1:7771`.
- Do testów załóż osobną sieć. Uśpiony MacBook znika z sieci razem ze swoimi dyskami.

## Nowe wydanie (dla opiekuna repozytorium)

Serwery przyjmują z panelu tylko wydania podpisane kluczem, którego część publiczna leży w `internal/update/release.pub`. Raz, przed pierwszym wydaniem, wklej klucz prywatny (cały plik PEM) na GitHubie: Settings → Secrets and variables → Actions → New repository secret, nazwa `JC_SIGN_KEY`. Trzymaj jego kopię poza GitHubem: bez niego trzeba ręcznie wgrać na każdy komputer wersję z nowym kluczem. Kto ma ten klucz albo może zmieniać repozytorium, może zainstalować swój program na wszystkich serwerach, więc włącz na GitHubie 2FA.

```sh
git tag v0.8.1 && git push origin main v0.8.1
```

W forku wygeneruj własną parę (`openssl genpkey -algorithm ed25519`), podmień `release.pub` i adres `base` w `internal/update/update.go`.

GitHub uruchomi testy, zainstaluje program na próbę na Ubuntu, uruchomi go na Debianie i dopiero wtedy opublikuje pliki. Lokalnie te same pliki tworzy `make -j4 packages` (wynik w `dist/packages`).
