# Jak uruchomić całość

Poradnik prowadzi od pustej kartki do sieci kilku serwerów w różnych miejscach. Każdą sieć stawiasz pod własną domeną; w przykładach jest to `cloud.example.com`. Sam serwer możesz też uruchomić bez domeny i dodać resztę później.

## Z czego to się składa

```
 przeglądarka ─► cloud.example.com          strona panelu i lista serwerów (Cloudflare, za darmo)
      │
      ├────────► node1.cloud.example.com    serwer publiczny ─┬─ dysk w chmurze (S3, FileJump, bunny…)
 aplikacja ────► node2.cloud.example.com    serwer publiczny ─┘
                          ▲
                          └── dom           serwer za NAT-em, tylko dyski, nic nie otwiera
```

| Pojęcie | Co to jest |
|---|---|
| **Serwer** (node) | komputer z junk-cloud. Każdy zna całą listę plików i ustawienia |
| **Dysk** | miejsce na dane: folder na serwerze albo konto u dostawcy |
| **Bucket** | przestrzeń na pliki z regułą, na których dyskach leżą i w ilu kopiach |
| **Klucz** | login i hasło aplikacji do wybranych bucketów |
| **Skarbiec** | dysk znajomego: przechowuje zaszyfrowane kawałki i nic nie wie o sieci |
| **Domena sieci** | wspólny adres panelu, np. `cloud.example.com`. Serwery są w jej poddomenach |

Pliki idą prosto między aplikacją a serwerem. Cloudflare podaje tylko stronę panelu i listę serwerów.

## Krok 0. Zaplanuj na kartce

Przy kilku serwerach wypełnij taką tabelę i trzymaj ją w menedżerze haseł, a nie w repozytorium:

| Nazwa | Gdzie stoi | Rola | Poddomena | HTTPS | Lokalne dyski |
|---|---|---|---|---|---|
| node1 | VPS | publiczny | `node1.cloud.example.com` | junk-cloud sam | brak |
| node2 | serwerownia | publiczny | `node2.cloud.example.com` | nginx na tej maszynie | `/mnt/dane` |
| dom | mieszkanie | tylko dyski | brak | brak | `/mnt/macierz` |

Zasady, które oszczędzają kłopotów:

- **Co najmniej jeden serwer publiczny**, a lepiej dwa w różnych miejscach. Serwery za NAT-em łączą się przez nie.
- **Ważne dane w dwóch kopiach** na dyskach, które nie padną razem, czyli w innym budynku lub u innego dostawcy.
- **Domenę sieci wybierz od razu.** Późniejsza zmiana to edycja `config.toml` na każdym serwerze, nowe poddomeny i ponowne dodanie passkeyów.
- **Aplikacja obok serwera:** jeśli stoi na tej samej maszynie, używa `http://127.0.0.1:7771` i korzysta z lokalnego cache.

## Krok 1. Domena

Potrzebujesz domeny, której DNS obsługuje Cloudflare (wystarczy darmowy plan). Poddomeny może też obsługiwać inny operator; wtedy rekordy dodajesz ręcznie i nie robisz kroku 4.

Token, dzięki któremu kreator sam doda poddomeny:

1. [dash.cloudflare.com/profile/api-tokens](https://dash.cloudflare.com/profile/api-tokens) → **Create Token**.
2. Szablon **Edit zone DNS** → **Use template**.
3. **Zone Resources**: Include → Specific zone → Twoja domena.
4. **Continue to summary** → **Create Token**. Zachowaj go do kroku 2.

## Krok 2. Pierwszy serwer

Otwórz port 443 TCP i zainstaluj według [instrukcji instalacji](instalacja.md). W kreatorze:

1. **Załóż nową sieć**, podaj hasło konta `admin` i **domenę sieci** `cloud.example.com`. To jedyne miejsce, w którym się ją wpisuje: następne serwery dostaną ją same.
2. Rola: **Publiczny serwer**.
3. Domena: `node1` i token z kroku 1. Kreator doda rekord.
4. HTTPS i sprawdzenie portów.
5. Na końcu **Włącz 2FA** (bez niego nie dołączysz kolejnych serwerów) i **Pobierz zestaw ratunkowy**.

Od teraz panel działa pod `https://node1.cloud.example.com/-/panel/`. Zapisz ten adres, przyda się, gdy Cloudflare nie działa.

## Krok 3. Kolejne serwery

Ta sama komenda instalacyjna, a w kreatorze **Dołącz do istniejącej sieci**:

- adres: `https://node1.cloud.example.com` (po kroku 4 także `https://cloud.example.com`),
- konto `admin`, hasło i kod 2FA.

Konta, buckety, klucze, dyski w chmurze i token DNS pobiorą się same. Potem:

- **serwer publiczny:** wybierasz nową poddomenę, np. `node2`,
- **serwer za NAT-em:** wybierasz **Tylko dyski** i dodajesz foldery. Na routerze nic nie zmieniasz.

Każdy serwer, także „tylko dyski”, dostaje klucze i całą bazę sieci. Na cudzym komputerze postaw [skarbiec](znajomi.md), a nie serwer.

VPN nie jest potrzebny. Jeśli go masz, zaznacz jego adres w kreatorze, a serwery będą najpierw próbować tej drogi.

## Krok 4. Wspólny panel na Cloudflare (opcjonalnie)

Daje jeden adres, który działa także podczas awarii serwerów i sam wybiera najszybszy z nich.

1. Usuń w DNS rekord samej nazwy `cloud`, jeśli istnieje. Poddomeny serwerów zostaw.
2. Utwórz **drugi** token, z szablonu **Edit Cloudflare Workers**.
3. Na dowolnym serwerze z Node.js 22 lub nowszym:

```sh
junk-cloud site -from http://127.0.0.1:7771 -out ~/junk-cloud-site
cd ~/junk-cloud-site
read -rsp 'Token Workers: ' CLOUDFLARE_API_TOKEN; echo; export CLOUDFLARE_API_TOKEN
npx wrangler@4 deploy
```

Folder `~/junk-cloud-site` zachowaj i po aktualizacji junk-cloud powtórz te komendy. Z kopii repozytorium to samo robi `make site-deploy` z tokenem w `.env`. Nowe serwery pojawiają się na stronie same.

## Krok 5. Dyski, bucket, klucz

W panelu:

1. **Dyski → Dodaj dysk.** Program sprawdzi zapis, odczyt i usuwanie. Folder lokalny należy do serwera, z którym panel jest połączony; zmienisz go, klikając `admin @ nazwa` u góry.
2. **Buckety → Nowy bucket.** „Kopie na każdym dysku” chronią przed awarią, „Zsumuj miejsce” daje najwięcej miejsca, ale bez kopii.
3. **Dostęp:** utwórz klucz S3 dla aplikacji i zaznacz jej buckety. Sekret zobaczysz tylko raz.
4. **Pobierz zestaw ratunkowy ponownie**, bo doszły nowe dyski.

## Krok 6. Podłącz aplikację

| Ustawienie | Wartość |
|---|---|
| Endpoint | `https://node1.cloud.example.com` albo `http://127.0.0.1:7771` na tej samej maszynie |
| Region | `us-east-1` |
| Adresowanie | path-style |
| Access key i secret key | z kroku 5 |

Domena sieci (`cloud.example.com`) nie jest endpointem plików. Aplikacja może jednak pytać ją o listę serwerów i wybrać najszybszy: [API i gotowy klient](api.md).

## Codzienna obsługa

| Chcę | Jak |
|---|---|
| Zobaczyć, co działa | panel → Pulpit i Serwery |
| Dostać wiadomość o awarii | panel → Dostęp → powiadomienia |
| Zaktualizować | `get.sh` z `sh -s update`, serwery po kolei, potem krok 4 |
| Wymienić dysk | [README: Awarie](../README.md#awarie) |
| Odłączyć serwer | Serwery → Odłącz |
| Przyjąć dysk znajomego albo dać mu miejsce | [Znajomi](znajomi.md) |
| Odtworzyć wszystko od zera | zestaw ratunkowy i `junk-cloud recover` |

## Gdy coś nie działa

| Objaw | Sprawdź |
|---|---|
| Kreator się nie otwiera | tunel SSH z [instrukcji](instalacja.md#3-otwórz-kreator) |
| Port 443 „zamknięty” | trzy miejsca: zapora systemu, zapora u dostawcy, przekierowanie na routerze |
| Port otwarty, ale domena nie działa | rekord „DNS only” (szara chmurka) i adres docelowy w proxy |
| Port 443 zajęty | działa tam nginx, Apache lub Caddy: wybierz „Mam już proxy” |
| Serwery się nie łączą | w Nginx Proxy Manager włącz „Websockets Support” |
| Błąd podpisu S3 | proxy musi przekazywać `Host` bez zmian; popraw też zegar serwera |
| Aplikacja nie widzi bucketu | uprawnienia klucza w panelu → Dostęp |
| Panel na Cloudflare pomija serwer | jego domena musi być poddomeną domeny sieci |
| Coś innego | `journalctl -u junk-cloud -n 100` |
