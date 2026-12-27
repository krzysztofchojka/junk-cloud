# junk-cloud: koncept

> Wiele tanich, wolnych i zawodnych dysków udaje jeden porządny. Twoje aplikacje widzą zwykłe S3.

To opis założeń z początku projektu. Część rozwiązań wyszła inaczej (np. panel bez Reacta, własny TLS zamiast WebSocketów); jak jest naprawdę, mówi [README](README.md). Miejsca oznaczone **[sprawdzić]** nie wynikają z dokumentacji i trzeba je przetestować.

## 1. Jak to działa w skrócie

- **Node** to jedna instancja junk-cloud na serwerze. Wszystkie node'y tworzą jedną sieć (klaster).
- **Provider** to miejsce na dane: MinIO/S3, FileJump, lokalny folder.
- **Bucket** to przestrzeń dla aplikacji, z regułą „na których providerach, w ilu kopiach, czy szyfrowane”.
- Każdy node ma pełną bazę metadanych, własny cache i może wystawiać S3.
- Node bez publicznego IP sam łączy się na zewnątrz do publicznych node'ów.

```
 Twoja aplikacja            Twoja aplikacja
       │ S3                       │ S3
 ┌─────▼──────┐   WSS/443   ┌─────▼──────┐   WSS/443   ┌────────────┐
 │ node VPS-1 │◄───────────►│ node VPS-2 │◄────────────│ node DOM   │
 │ publiczny  │  metadane   │ publiczny  │  wychodzące │ za NAT-em  │
 │ cache 50GB │  + dane     │ cache 20GB │             │ cache 200GB│
 └──┬──────┬──┘             └──┬──────┬──┘             └─────┬──────┘
    │      │                   │      │                      │
  MinIO  FileJump            MinIO  FileJump           /mnt/dysk (lokalny)
```

Do chmury (MinIO, FileJump) każdy node łączy się **bezpośrednio**. Do lokalnego folderu ma dostęp tylko jego node, a reszta sięga do niego przez sieć junk-cloud.

**Zalecany układ:** stawiaj node na tym samym serwerze co aplikacja i podawaj jej `http://localhost:9000`. Aplikacja dostaje szybki lokalny cache i nie zależy od jednego centralnego adresu.

## 2. Najważniejsze decyzje

| Temat | Wybór | Dlaczego |
|---|---|---|
| Język | Go, jeden plik binarny + usługa systemd, bez Dockera (amd64, arm64) | dobre strumieniowanie i sieć, prosta instalacja |
| Baza | SQLite na każdym node | zero dodatkowych usług, node działa też bez sieci |
| Synchronizacja | w czasie rzeczywistym po WebSocket + wyrównanie po rozłączeniu | patrz rozdz. 4 |
| Dostęp dla aplikacji | **S3** główny, potem WebDAV, SFTP i Samba; linki dla ludzi | S3 obsługuje prawie wszystko; FTP pomijam, bo wymaga wielu portów, a bez TLS nie szyfruje haseł ani danych |
| Zapis u providerów | kawałki po 32 MiB, nigdy nienadpisywane | patrz rozdz. 3 |
| Panel | React + TypeScript + React Flow, wbudowany w binarkę | React Flow to gotowy edytor węzłów dla pipeline managera |

**Punkt odniesienia:** rclone (licencja MIT) ma już `union`, `crypt`, `chunker` i `serve s3`. Na jednej maszynie da się z tego złożyć namiastkę. Junk-cloud dodaje wspólną bazę wielu node'ów, automatyczną naprawę kopii, cache w sieci i panel. Backendy rclone warto później podpiąć jako adapter, co da dziesiątki providerów bez pisania sterowników.

## 3. Model danych

```
bucket/klucz ──► wersja ──► kawałek 0 ──► kopia @ MinIO      [ok]
                       │              └─► kopia @ FileJump   [brakuje → kolejka]
                       └──► kawałek 1 ──► ...
```

- **Nadpisanie tworzy nową wersję.** Kawałki są niezmienne, więc cache nigdy nie jest nieaktualny, a konflikt nie psuje pliku.
- **Losowe nazwy** kawałków, folder `<wybrany-folder>/junk-cloud/<id-klastra>/data/ab/<losowe-id>`. Folder główny ustawiasz osobno dla każdego providera.
- **Kopia zapamiętuje ścieżkę i ID u providera.** API FileJump działa na ID, a WebDAV na ścieżkach. Bez obu nie da się przełączać metod.
- **Pakowanie małych plików** ustawiane per provider: na MinIO mały plik leży osobno, a na FileJump wiele małych trafia do jednej paczki. Kopia zapamiętuje paczkę, `offset` i `length`. Po usunięciu części plików paczka jest w tle przepisywana.
- **Bez deduplikacji** na start: komplikuje usuwanie i szyfrowanie.

**Utrata bazy = utrata danych**, bo u providerów leżą tylko anonimowe kawałki. Dlatego zaszyfrowana kopia bazy musi regularnie trafiać do co najmniej dwóch providerów, a odtworzenie klastra z samego zestawu ratunkowego musi być testowane.

## 4. Sieć i wymiana baz

**Łączność**
- Dwa stałe połączenia WSS na porcie 443: sterujące i na dane. Duży transfer nie blokuje wtedy metadanych.
- Node za NAT-em łączy się do kilku publicznych node'ów naraz. Dwa node'y za NAT-em rozmawiają przez publiczny, którego transfer trzeba wliczać w limity.
- Dołączanie: panel generuje jednorazowy token, potem node ma własny klucz Ed25519, który można unieważnić.
- Role: **pełny**, **tylko dysk** (bez kluczy szyfrujących), **tylko przekaźnik** (bez kluczy i metadanych, dobry na VPS, któremu nie ufasz).

**Metadane**
1. Każda zmiana to wpis w dzienniku node'a, od razu rozsyłany do pozostałych.
2. Po powrocie node mówi „od ciebie mam do wpisu 4812” i dostaje brakujące.
3. Kolejność ustala zegar HLC (odporny na drobne różnice czasu). Przy równoczesnym zapisie wygrywa nowszy, a drugi zostaje jako poprzednia wersja.
4. Gdy node nie zna pliku, przed odpowiedzią 404 **pyta pozostałe**.

**Ograniczenia tego wyboru**
- Zaraz po nadpisaniu inny node może przez chwilę podać starszą wersję. Opcja bucketu „zawsze pytaj sieć” to usuwa kosztem opóźnienia.
- Operacje typu „zapisz tylko, jeśli nie istnieje” nie są pewne między node'ami. Bucket używany do blokad dostanie jeden **node domowy**, przez który idą zapisy.
- Limity kont liczone w wielu miejscach są przybliżone, więc można je lekko przekroczyć.

Alternatywą jest konsensus (Raft), ale wtedy node odcięty od większości nie może zapisywać. Przy domowych serwerach za NAT-em to gorszy układ.

## 5. Zapis, odczyt, awarie

**Zapis:** aplikacja → cache na dysku → podział i szyfrowanie → providerzy. Kiedy aplikacja dostaje „OK”, ustawiasz na buckecie:

| Tryb | „OK” gdy | Ryzyko |
|---|---|---|
| Szybki | dane są w cache node'a | awaria tego node'a przed wysyłką = utrata pliku |
| **Bezpieczny** (domyślny) | jest 1 kopia u providera | chwilowo tylko jedna kopia |
| Paranoiczny | są wszystkie kopie | tempo najwolniejszego dysku |

**Odczyt:** własny cache → cache innego node'a albo najszybszy provider (według pomiarów) → kolejny provider. Gdy pierwszy zwleka, równolegle rusza drugi.

**Cache**
- Rozmiar ustawiany per node, opcjonalnie rezerwacja per bucket; wypada to, co najdawniej używane.
- Kawałki jeszcze niewysłane są **przypięte** i nie mogą wypaść.
- Gdy cache zapełni się niewysłanymi danymi, zapis zwalnia, a potem zwraca `503 SlowDown`. Nigdy nie gubi danych po cichu.

**Awaria providera**

```
ONLINE → ZWOLNIŁ → OFFLINE ──(wrócił)──► NADRABIA → ONLINE
                      └──(decyzja lub N dni)──► MARTWY → odbudowa kopii gdzie indziej
```

- Lista braków to porównanie „ile kopii ma być” z „ile jest”, więc przeżywa restart.
- Źródło nadrabiania: własny cache → cache innych node'ów → inny provider z kopią.
- Wysyłka ma priorytety: najpierw dane z jedną kopią, na końcu przenosiny.
- Okresowa kontrola porównuje listę plików, a losową próbkę pobiera i sprawdza sumę.

**Usuwanie:** najpierw znacznik, a kawałki znikają po karencji (domyślnie 7 dni) i tylko gdy wszystkie aktywne node'y znają to usunięcie. Node nieobecny ponad 30 dni musi pobrać bazę od nowa, żeby nie „wskrzesił” usuniętych plików.

### Dwa główne rodzaje danych

| | HLS (`.m3u8`, `.ts`) | Backupy i ISO |
|---|---|---|
| Problem | tysiące małych plików, liczy się czas startu | setki GB, liczy się ciągły transfer |
| Zapis | od razu na szybki dysk (MinIO, macierz), na FileJump w paczkach | multipart, kawałki wysyłane równolegle, wznawianie po przerwie |
| Odczyt | po segmencie 41 z wyprzedzeniem idą do cache 42, 43, 44… | `Range` i kilka kawałków naraz |
| Cache | tak, playlisty z krótką ważnością | tylko przelotowo, żeby jedno ISO nie wyrzuciło z cache wszystkich streamów |

Panel daje gotowe profile bucketu: **Streaming**, **Backup / ISO**, **Uniwersalny**. Każde ustawienie da się potem zmienić.

### Punkty dostępowe i macierz HDD

- Każdy node wystawia te same buckety i te same klucze S3, pod własną domeną z TLS. Aplikacja łączy się z najbliższym.
- Odczyt wybiera najszybsze źródło mierzone **z danego node'a**, więc w każdym mieście może to być inny dysk.
- Regułę bucketu można oprzeć na lokalizacji, np. „jedna kopia w domu, druga w innym kraju”.
- Macierz podłączasz jako folder na gotowym systemie plików. Za RAID/ZFS i wymianę dysków odpowiada system, a junk-cloud za kopie między serwerami.
- Folder na HDD ma limit równoległych operacji, żeby głowice nie skakały, oraz rezerwę wolnego miejsca. Jeśli dysk się nie zamontuje, plik-znacznik chroni przed zapisem do pustego katalogu.

## 6. Providerzy

Wspólny interfejs sterownika: `Put`, `Get(zakres)`, `Stat`, `Delete`, `List`, `Usage`, `Capabilities`.

**Kilka metod na providera.** Każda ma osobno mierzone opóźnienie, prędkość i błędy, oddzielnie dla wysyłania, pobierania i listowania. Po serii błędów metoda jest odstawiana i co jakiś czas próbowana ponownie. Przełączenie wymaga wyraźnej przewagi, żeby nie skakać co chwilę. Metodę można też przypiąć ręcznie.

### FileJump: co wynika z dokumentacji

| Metoda | Adres | Uwagi |
|---|---|---|
| REST API | `https://filejump.com/api` | token Bearer, zwykły upload do 100 MB |
| Szybki upload | `https://uploads.filejump.com/api/upload` | ten sam token, „unthrottled”, obowiązuje limit prędkości planu |
| WebDAV | `https://uploads.filejump.com/dav/` | e-mail + **osobny** token WebDAV |
| WebDAV w częściach | `https://uploads.filejump.com/dav/files/<email>` | protokół Nextcloud, ponawianie części, sumy SHA1/SHA256 |

Wyniki testów na żywo są w [docs/filejump.md](docs/filejump.md). Wpływ na projekt:
- **Podział zadań:** pobieranie przez REST (49 MiB/s, WebDAV tylko 0,3), usuwanie przez WebDAV (REST zostawia plik w koszu), wysyłanie dowolną z metod w ok. 8 połączeniach.
- **Wysyłanie ma sufit ok. 2 MiB/s**, czyli 100 GB w ok. 13 godzin. FileJump nadaje się na drugą kopię wysyłaną w tle, a pierwsza powinna trafiać na MinIO lub macierz.
- **Limit zapytań:** serwer zgłasza 600, dokumentacja 60 na minutę i 100 pobrań na minutę. Sterownik trzyma się nagłówków, zwalnia po `429`, a node'y dzielą się pulą. Pakowanie małych plików nadal ma sens.
- **Nie wolno używać `/trash/empty`**, bo skasowałoby też Twoje prywatne pliki z kosza.
- **Do sprawdzenia:** wysyłanie bezpośrednio do magazynu, zakres limitu, maksymalny rozmiar pliku i regulamin.

### Limity i uprawnienia

- **Provider:** maks. dane, transfer na miesiąc w górę/dół, prędkość, zapytania/min, maks. rozmiar pliku, godziny pracy, tryb tylko do odczytu.
- **Konto i klucz S3:** pojemność, transfer, prędkość, dozwolone buckety i prefiksy, osobno odczyt/zapis/usuwanie/listowanie, data ważności.
- **Role w panelu:** admin, operator, użytkownik, podgląd.

## 7. Bucket i pipeline manager

Układanka czytana od lewej do prawej:

```
[MinIO]────┐
           ├─►[ MIRROR ×2 ]─►[ SZYFR ]─►[ CACHE ]─►( bucket: zdjecia )─► S3
[FileJump]─┘
```

Klocki łączące: **Mirror** (jak RAID 1), **Pula** (sumuje pojemność, bez ochrony) i **Mirror z pul**. Kodowanie nadmiarowe (jak RAID 5/6) dopiero później.

- Edytor pozwala tylko na sensowne połączenia i zapisuje regułę, a nie dowolny program.
- Przed zastosowaniem zmiany pokazuje plan: „skopiuję 412 GB, usunę 0, transfer z FileJump 412 GB”.
- Ostrzega przed pozornym mirrorem, np. dwa foldery na tym samym dysku albo dwa konta u tego samego dostawcy.

Mirror **nie jest backupem**: skasowany plik znika z obu kopii. Dlatego buckety mają domyślnie włączone wersje i karencję usuwania.

### Ochrona danych

| Tryb | Co widzi provider | Kiedy |
|---|---|---|
| Jawny | oryginalne nazwy i pliki, bez dzielenia | chcesz mieć dostęp także z panelu providera |
| Zaciemniony | losowe nazwy i kawałki, treść do odczytania | tylko porządek; **to nie jest ochrona** |
| **Szyfrowany** (domyślny) | losowe nazwy i nieczytelne dane | wszystko na tanich dyskach |

- AES-256-GCM, osobny klucz na każdą wersję pliku, szyfrowanie ramkami 64 KiB, żeby dało się czytać fragment (np. przewijać wideo).
- Klucz pliku jest zaszyfrowany kluczem bucketu, a ten kluczem klastra. Wymiana klucza nadrzędnego nie wymaga ponownego wysyłania danych.
- Klucz bucketu można wygenerować, wkleić własny i pobrać.
- **Zestaw ratunkowy:** plik chroniony hasłem z kluczami i danymi do odtworzenia bazy. Panel wymaga pobrania go przed utworzeniem pierwszego szyfrowanego bucketu.
- Provider nadal widzi ilość danych i godziny aktywności. Przejęty pełny node ma klucze, więc szyfrowanie chroni przed providerem, a nie przed włamaniem na serwer.

### Konta

Hasła w Argon2id, 2FA przez aplikację (TOTP) z kodami zapasowymi, możliwość wymuszenia 2FA dla adminów, ponowne potwierdzenie przy pobieraniu kluczy, dziennik zdarzeń. Aplikacje używają kluczy S3, których 2FA nie obejmuje, stąd ich wąskie uprawnienia i data ważności.

## 8. Wygląd: „iDRAC, ale serwerownię prowadzi protogen”

**Zasada:** układ i dane są w pełni poważne, a żart siedzi w maskotce i pustych stanach. Komunikat błędu najpierw mówi, co się stało i co zrobić.

**Kolory:** tło `#0c0d13`, panele `#14161f` i `#1b1e2b`, linie `#282c3d`, tekst `#eceef6`, akcent `#46e0d2`, OK `#3ddc97`, uwaga `#ffb454`, błąd `#ff5d6c`, font Manrope. Liczby i identyfikatory fontem o stałej szerokości.

**Maskotka:** protogen w bluzie admina, z identyfikatorem i kablem ethernet zamiast smyczy. Stoi z boku pulpitu jak postać w CrystalDiskInfo, a wizjer pokazuje **prawdziwy stan klastra**:

| Stan | Wizjer | Tekst |
|---|---|---|
| Wszystko OK | `^ ^` | „Wszystkie dyski mruczą.” |
| Synchronizacja | pasek postępu | „Noszę kawałki. 1 284 zostało.” |
| Provider zwolnił | `- -` | „FileJump odpowiada po 4,2 s. Karmię z cache.” |
| Provider offline | `x _ o` | „MinIO nie żyje od 12 min. 318 kawałków czeka.” |
| Zagrożone dane | `! !` | „37 plików ma tylko 1 kopię.” (bez żartów) |
| Brak bucketów | `? ?` | „Pusto. Nawet kurz się nie zreplikował.” |

Ustawienia: maskotka pełna / mała / wyłączona. Stan zawsze widać też jako ikonę i tekst, nie tylko kolor.

**Ekrany**
1. **Pulpit:** zdrowie klastra, pliki z za małą liczbą kopii, kolejka, transfer, cache, ostatnie zdarzenia.
2. **Providerzy:** stan, metody dostępu z pomiarami, limity, zajętość.
3. **Pipeline:** edytor klocków z planem zmian.
4. **Buckety:** reguły, wersje, klucze, przeglądarka plików z podglądem położenia kopii.
5. **Node'y:** mapa połączeń, role, cache, token dołączenia.
6. **Zadania:** nadrabianie, kontrole, przenosiny; pauza i priorytet.
7. **Dostęp:** konta, 2FA, klucze S3, uprawnienia.
8. **Dziennik i alerty:** webhook, Discord, e-mail.

## 9. Kolejność budowy

Każdy etap kończy się czymś, czego da się używać.

| Etap | Zakres | Gotowe, gdy |
|---|---|---|
| 0. Testy | sprawdzenie FileJump i MinIO na żywo | znamy realne limity i metody |
| 1. Jeden node | S3 i FileJump (REST + WebDAV), folder lokalny, mirror, szyfrowanie, cache z wyprzedzeniem, pakowanie małych plików, kolejka braków, kopia bazy, S3 dla aplikacji, prosty panel z 2FA | wyłączam MinIO w trakcie zapisu, włączam i kopie same się wyrównują; odtwarzam wszystko na czystym serwerze |
| 2. Wiele node'ów | WSS, dziennik zmian, NAT, zdalne foldery, cache innych node'ów | plik zapisany na VPS czytam z domu za NAT-em i odwrotnie |
| 3. Wygoda | edytor pipeline, automatyczny wybór metody z panelem pomiarów, limity, role, maskotka w pełnej wersji | układam bucket bez dotykania konfiguracji |
| 4. Rozbudowa | WebDAV i SFTP dla użytkowników, adapter rclone, kodowanie nadmiarowe | według potrzeb |

Identyfikator node'a, dziennik zmian i zegar HLC muszą być w bazie **od etapu 1**, choć node jest jeden. Dokładanie ich później oznaczałoby przebudowę.

Zakres S3 na etap 1: Put/Get/Head/Delete/Copy, List v2, multipart, `Range`, linki podpisane. Przed pisaniem własnego serwera S3 warto sprawdzić gotowe w Go (versitygw, gofakes3), w tym ich licencje i stan rozwoju **[sprawdzić]**.
