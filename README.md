# junk-cloud

**Wiele tanich, wolnych i zawodnych dysków udaje jeden porządny.** Aplikacje widzą zwykłe S3, SFTP, Sambę lub WebDAV. Dostawcy widzą tylko zaszyfrowane kawałki o losowych nazwach. Całością opiekuje się protogen w bluzie.

*Self-hosted storage that joins cheap, slow and unreliable providers into mirrored, encrypted S3 buckets, synced live across your servers. Single Go binary, no Docker. The panel and docs are in Polish.*

![Pulpit](docs/img/pulpit.png)

> Wersja 1.1.0. Jedyną kopię ważnych danych trzymaj także poza junk-cloud, jak przy każdym dysku.

## Co potrafi

- **Łączy dyski** z różnych miejsc: foldery lokalne, S3/MinIO, FileJump, bunny.net Storage, SFTP, FTP/FTPS i Samba.
- **Kopie jak RAID 1:** gdy dysk padnie, czyta z innego, a po powrocie sam uzupełnia braki.
- **Suma miejsca:** 3 dyski po 50 GB jako jeden bucket 150 GB. Pliki nie są cięte między dyski, więc awaria zabiera tylko to, co leżało na zepsutym. Kopie i sumę można łączyć.
- **Szyfruje** treść (AES-256-GCM) i ukrywa nazwy, zanim cokolwiek opuści serwer.
- **Kilka serwerów, jedna sieć:** ustawienia i lista plików są wspólne, a serwery bez publicznego adresu też działają.
- **Dyski znajomych:** znajomy udostępnia miejsce i widzi tylko statystyki. Możesz mu dać konto do własnych bucketów, z limitem na każdym dysku ([opis](docs/znajomi.md)).
- **Pliki w panelu:** podgląd, wysyłanie plików i folderów, usuwanie, pobieranie folderu jako ZIP i rozpakowywanie archiwów.
- **Linki:** folder otwarty w przeglądarce z podglądem zdjęć i filmów. Goście pobierają i dodają swoje pliki bez konta.
- **Cache z limitem** i wyprzedzanie odczytu dla HLS, dzięki którym wolny dostawca nie zacina filmu.
- **Małe pliki w paczkach** u dostawców, którzy ich nie lubią.
- **Własne API:** aplikacja pyta o serwery z jej bucketem i wybiera najszybszy ([docs/api.md](docs/api.md), w panelu pod `/docs/`, bez logowania).
- **Panel** z rolami, 2FA, passkeyami, limitami, dziennikiem i powiadomieniami (Discord, ntfy, webhook).
- **Panel na Cloudflare:** strona działa także wtedy, gdy padną serwery, a sama łączy się z najszybszym z nich.
- **Zestaw ratunkowy:** jeden plik i hasło odtwarzają całość na czystym serwerze.

![Buckety](docs/img/buckety.png)

## Instalacja

- **[Jak uruchomić całość](docs/poradnik.md):** plan, domena, kilka serwerów, dyski, pierwsza aplikacja.
- **[Instalacja jednego serwera](docs/instalacja.md):** od pustego systemu do działającej usługi, także na macOS.
- **[Znajomi](docs/znajomi.md):** cudzy dysk w Twojej sieci i miejsce dla znajomego.

W skrócie, na Ubuntu lub Debianie (x86-64 i ARM64):

```sh
curl -fsSL https://github.com/krzysztofchojka/junk-cloud/releases/latest/download/get.sh | sudo sh
```

Komenda wypisze adres kreatora, który otwierasz w przeglądarce. Kolejne wersje instalujesz przyciskiem w panelu (Serwery), a ręcznie tą samą komendą z `sudo sh -s update`. Z kodu źródłowego (Go w wersji z `go.mod` i `make`): `make release`, skopiuj `dist/` na serwer i uruchom tam `sudo ./install.sh`.

Kreator zakłada nową sieć albo dołącza serwer do istniejącej, a potem prowadzi przez domenę, HTTPS, porty i dyski. Działa na porcie 7770, tylko z kodem z terminala, i wyłącza się po zakończeniu albo po 3 godzinach. Gdy port blokuje zapora, użyj tunelu: `ssh -L 7770:127.0.0.1:7770 serwer`. Do kroków po zalogowaniu wrócisz w każdej chwili: Serwery → Kreator serwera.

Bez przeglądarki: `sudo ./install.sh init NAZWA` (pierwszy serwer, wypisze hasło) albo `sudo ./install.sh join NAZWA`.

| Co | Gdzie |
|---|---|
| Ustawienia | `/etc/junk-cloud/config.toml`, zmiany po `systemctl restart junk-cloud` |
| Baza, klucze, cache | `/var/lib/junk-cloud` |
| Log | `journalctl -u junk-cloud` |

Usługa działa jako użytkownik `junkcloud`, więc folder dodawany jako dysk musi do niego należeć: `chown junkcloud: /mnt/macierz`. Dysk z exFAT lub NTFS nie pamięta właściciela: [ustaw go przy montowaniu](docs/znajomi.md#dysk-usb-z-exfat-lub-ntfs).

## Pierwsze kroki

1. Zaloguj się, zmień hasło i włącz 2FA (Dostęp).
2. Dodaj dyski. Program sam sprawdzi zapis, odczyt i usuwanie.
3. **Pobierz zestaw ratunkowy** i trzymaj go poza tymi serwerami, a hasło w menedżerze haseł. Pobierz go ponownie po dodaniu dysku.
4. Utwórz bucket i wybierz układ dysków.
5. Dostęp → Nowy dostęp: wybierz S3, SFTP, Sambę lub WebDAV, a panel pokaże, co wpisać w programie. Uprawnienia zmienisz później bez wymiany hasła.
6. Ustaw powiadomienia (Dostęp). Przychodzą, gdy dysk lub serwer nie działa ponad 2 minuty, i gdy wróci.

Najszybciej jest postawić junk-cloud na tym samym serwerze co aplikacja i podać jej `http://127.0.0.1:7771`.

### Logowanie odciskiem palca

Dostęp → Moje konto → Dodaj passkey. Zastępuje hasło i kod 2FA; działa z Touch ID, Windows Hello, telefonem i kluczem sprzętowym. Panel musi być otwarty przez `https://` i domenę. Passkey dodany na `cloud.example.com` działa też w panelach `node1.cloud.example.com` i dalszych poddomen. Hasło i 2FA zostają jako zapas i do dołączania serwerów.

## Układ dysków

![Nowy bucket](docs/img/nowy-bucket.png)

Każde pole „Kopia” to jedna pełna kopia bucketu. Kilka dysków w jednym polu sumuje miejsce.

| Układ | Przykład | Miejsce | Gdy padnie jeden dysk |
|---|---|---|---|
| Kopie | A \| B | mniejszy z dysków | nic nie ginie |
| Suma | A + B + C | suma | giną pliki z tego dysku |
| Suma z kopią | A + B + C \| D | mniejsza ze stron | nic nie ginie |

W sumie cały plik trafia na jeden dysk, wybierany według wolnego miejsca. Dzieli się tylko wtedy, gdy na żadnym dysku nie zmieści się w całości, gdy dysk zapełni się lub padnie w trakcie zapisu albo gdy rozmiaru nie było wiadomo z góry (SFTP, Samba, wysyłanie S3 w częściach).

### Wolny dysk

- **Odczyt:** pobieranie zaczyna się od najszybszej kopii. Gdy dysk zwolni w trakcie, po ok. 3 s program przechodzi na inną kopię od tego samego miejsca, o ile skończy ona co najmniej dwa razy szybciej. Zamulony dysk stopniowo dostaje kolejne szanse.
- **Zapis w kopiach:** w trybie bezpiecznym aplikacja czeka tylko na najszybszą kopię, a wolniejsze dyski nadrabiają w tle. W trybie „wszystkie kopie” czeka na najwolniejszy.
- **Wpis o pliku:** oprócz trybu szybkiego aplikacja dostaje potwierdzenie dopiero, gdy o pliku wie też drugi serwer. Gdy żaden inny nie odpowiada (najwyżej 3 s czekania), zapis i tak się udaje, żeby awaria jednego nie zatrzymała drugiego. Jeśli taki odcięty serwer przepadnie, zanim odzyska łączność, przepadną wpisy od ostatniej kopii bazy (robi się co godzinę), a z nimi pliki.
- **Zapis w sumie dysków:** nowe pliki omijają dysk wolniejszy niż 1 MiB/s i zarazem 4 razy wolniejszy od najlepszego, dopóki gdzie indziej jest miejsce. Plik już zaczęty zostaje na swoim dysku, bo pliki nie są cięte.

### Cache

Rozmiar ustawia `[cache] size`. Wysyłane pliki mogą być większe od cache: gdy zapełnią go dane bez żadnej kopii, program spowalnia nadawcę. Z cache znikają kolejno: dane mające już wszystkie kopie i przez nikogo nieczytane, potem dane najdawniej czytane. Dane, na które czeka wolniejszy dysk, mogą zająć połowę cache; resztę program pobierze później z szybszej kopii, co liczy się do jej transferu.

## Dyski i dostawcy

| Typ | Co wpisać | Uwagi |
|---|---|---|
| Folder na serwerze | ścieżka | rozpoznaje dysk po znaczniku, więc nie zapisze obok, gdy dysk się odmontuje |
| S3 / MinIO | adres, bucket, klucze | |
| FileJump | tokeny WebDAV i API | nigdy nie używa kosza; [pomiary](docs/filejump.md) |
| bunny.net Storage | strefa i jej hasło (Storage → Access) | zamiast hasła może być klucz API konta: zostanie użyty raz i nie jest zapisywany |
| SFTP | adres, hasło lub klucz SSH | zapamiętuje klucz serwera i odmawia, gdy się zmieni |
| FTP / FTPS | adres, konto | bez TLS hasło idzie otwartym tekstem; treść i tak jest zaszyfrowana |
| Samba (SMB) | adres, udział, konto | wymaga SMB 2 lub nowszego |

Dysk dostępny tylko z jednej sieci (NAS w domu) przypisz do serwera, który go widzi. Pozostałe skorzystają z niego przez ten serwer.

## Wystawianie bucketów

Każdy dostęp (Dostęp → Nowy dostęp) jest do jednej usługi. Login to access key, a hasło to secret key. „Jak podłączyć” pokazuje host, port i folder dla wybranego serwera. Klucze sprzed wersji 0.9.0 działają dalej we wszystkich usługach.

- **S3** działa dla każdego bucketu, ale tylko z adresami path-style (`serwer/bucket`). Cyberduck i WinSCP domyślnie łączą się z `bucket.serwer`, więc pokażą listę bucketów i nie wejdą do środka. Dla Cyberducka i Mountain Ducka pobierz z panelu gotową zakładkę (Dostęp → Jak podłączyć), a w WinSCP ustaw Zaawansowane → Środowisko → S3 → styl adresu URL: ścieżka (Path).
- **SFTP, Samba i WebDAV** pokazują tylko wystawione buckety. Nowy dostęp wystawia zaznaczone sam, a ręcznie robisz to przez Buckety → Usługi.
- **WebDAV** działa też pod adresem S3 (`https://serwer/-/dav/bucket`), więc z internetu wystarczy port 443.
- **Samba** przyjmuje połączenia tylko z sieci prywatnych (LAN, VPN). Obsługuje SMB 2 z podpisywaniem, bez szyfrowania i bez blokad plików, więc nie otwieraj na niej baz danych ani jednego dokumentu z dwóch komputerów naraz.
- **FTP** nie ma od wersji 0.9.0, bo wymagało kilkunastu otwartych portów. Dyski u dostawców FTP działają dalej.

```sh
sftp -P 7775 ACCESS_KEY@10.8.0.1
```

Wysyłki SFTP nie da się wznowić od środka, a przerwany plik nie zostaje w buckecie.

## Pliki w panelu

Zakładka **Pliki** pokazuje obrazy, filmy, dźwięk i tekst na miejscu, a PDF w nowej karcie. Pliki i całe foldery wyślesz przyciskiem albo przeciągając je na listę. Gdy nazwa jest zajęta, panel pyta: zostawić oba, zastąpić czy pominąć.

- **Folder jako ZIP** pobiera się jednym strumieniem, bez kompresji.
- **Rozpakuj** działa dla każdego pliku `.zip` w buckecie, a po wysłaniu pojedynczego archiwum okno otwiera się samo. Przed startem widać, co i gdzie powstanie. Do wyboru jest nowy folder albo obecny, z folderem głównym archiwum lub bez.
- Rozpakowuje serwer, ale kartę trzeba zostawić otwartą. Przerwane rozpakowywanie zostawia to, co już zapisało.
- **Usuwanie:** pojedynczy plik, folder z zawartością albo zaznaczone pozycje. Panel najpierw mówi, ile plików zniknie. Nie da się tego w nim cofnąć.
- Przy rozpakowywaniu pomijane są pliki z hasłem, ze ścieżką wychodzącą poza folder i puste foldery. Archiwum może mieć do 100 tysięcy plików.
- Konto z rolą podglądu widzi tylko listę plików.
- Treść idzie prosto z adresu S3, z przepustką w adresie ważną 6 godzin. Zmiana hasła albo zablokowanie konta unieważnia ją od razu, a wylogowanie nie.

## Linki

Buckety lub Pliki → **Udostępnij linkiem** otwiera folder w przeglądarce każdemu, kto ma adres. Panel pokazuje też kod QR.

- Trzy tryby: tylko oglądanie i pobieranie, także dodawanie, albo samo dodawanie, w którym goście nie widzą cudzych plików.
- Gość nie skasuje ani nie podmieni pliku. Plik o zajętej nazwie dostaje dopisek „(2)”.
- Można dodać hasło, datę ważności i limit wielkości pliku. Bez hasła zabezpiecza tylko losowa końcówka adresu, więc każdy, komu ktoś prześle link, też wejdzie.
- Miniatury powstają dla JPEG, PNG i GIF. Zdjęcia HEIC z iPhone'a pokaże tylko Safari, a w innych przeglądarkach trzeba je pobrać.
- Z panelem na Cloudflare link ma adres `https://cloud.example.com/s/…` i łączy się z najszybszym serwerem. Bez niego prowadzi do tego serwera.

## Kolejny serwer

Uruchom na nim `sudo ./install.sh` i wybierz „Dołącz do istniejącej sieci”. Podajesz adres panelu, konto administratora i kod 2FA (konto musi mieć 2FA) albo jednorazowy token z Serwery → Dodaj serwer. Konta, dyski sieciowe, buckety i klucze pobiorą się same. Dodajesz tylko dyski podłączone do tego komputera.

Nowy serwer najpierw pobiera listę plików. Do końca nie naprawia kopii i nie obsługuje aplikacji (S3 i `/-/health` odpowiadają 503), a po przerwie wznawia pobieranie. Przy setkach tysięcy plików trwa to kilkanaście minut na szybkim dysku, a na wolnym (np. najtańsza maszyna w chmurze) nawet godziny; koniec widać w dzienniku panelu.

Włącz na każdym serwerze synchronizację czasu (NTP). Przy różnicy ponad 5 minut serwery przestają wymieniać dane i wstrzymują sprzątanie, a zapisów z przyszłości pozostałe nie przyjmują. Po poprawieniu zegara wszystko wyrównuje się samo.

VPN nie jest potrzebny. Serwery łączą się przez port 443 tego, który ma domenę z HTTPS, a w środku i tak używają własnego szyfrowania z wzajemnym sprawdzeniem kluczy. Jeśli jest VPN i `[cluster] advertise`, najpierw próbują przez VPN.

| Serwer | Co otworzyć | Jak działa |
|---|---|---|
| Publiczny | 443 | aplikacje i panel łączą się z nim z internetu |
| Za NAT-em, „tylko dyski” | nic | sam łączy się z publicznymi i udostępnia im swoje dyski; bezpośrednio działa w sieci lokalnej |

Oba rodzaje to pełne serwery: mają klucze i całą bazę. Na cudzym komputerze postaw [skarbiec](docs/znajomi.md).

Dane z dysku za NAT-em idą przez łącze tego serwera, więc odczyt z zewnątrz ogranicza jego prędkość wysyłania. W sieci musi być co najmniej jeden serwer publiczny.

### Rekord DNS z kreatora

Kreator sam doda subdomenę w Cloudflare, jeśli dostanie token:

1. [dash.cloudflare.com/profile/api-tokens](https://dash.cloudflare.com/profile/api-tokens) → Create Token.
2. Szablon „Edit zone DNS” → Use template.
3. Zone Resources: Include → Specific zone → Twoja domena.
4. Continue to summary → Create Token.
5. Wklej w panelu: Serwery → Kreator serwera → Domena.

Token leży zaszyfrowany we wspólnej bazie i wystarcza dla wszystkich serwerów. To inny token niż ten do `make site-deploy`. Bez niego kreator pokaże rekord do dodania ręcznie.

### Domeny serwerów

Nazwę serwera zmienisz przez Serwery → **Zmień nazwę**.

Serwery → wybierz serwer → Domena i adresy. Panel sprawdzi, które usługi odpowiadają pod domeną i czy to na pewno ten serwer. Zapisane adresy widać w panelu każdego serwera i w API.

Dobrze sprawdza się jedna nazwa na serwer (`node1.example.com`, `node2.example.com`) i osobna dla panelu. W Cloudflare ustaw dla nazw serwerów „DNS only”: pośrednik ogranicza wielkość wysyłanych plików, nie przepuszcza SFTP i zafałszuje pomiar opóźnienia.

## Panel na Cloudflare

Stronę panelu (HTML, JS, CSS) może podawać Cloudflare Workers, w darmowym planie. Serwery wystawiają wtedy tylko API. Strona mierzy opóźnienie do każdego serwera, łączy się z najszybszym i przechodzi na inny, gdy ten padnie. Logowanie jest wspólne, więc zmiana serwera nie wylogowuje.

```
przeglądarka ── cloud.example.com        Cloudflare: strona i /nodes.json
     └───────── node1.cloud.example.com   https://…/-/panel/api/ na adresie S3
                node2.cloud.example.com
```

1. Każdy serwer ma publiczny adres S3 z HTTPS **w poddomenie strony** (Serwery → Domena i adresy), w DNS jako „DNS only”. Nie trzeba otwierać nowych portów.
2. Na każdym serwerze w `config.toml`, potem restart usługi:

   ```toml
   [panel]
   site = "https://cloud.example.com"
   ```

   Serwer dołączony później dostanie to ustawienie sam.
3. W Cloudflare usuń rekord DNS samej strony (`cloud`), jeśli istnieje, i utwórz token API z szablonu „Edit Cloudflare Workers”.
4. Wpisz `CLOUDFLARE_API_TOKEN=…` do `.env` i uruchom `make site-deploy`. Powtórz po aktualizacji junk-cloud.

**Nowe serwery** nie wymagają ponownego wdrożenia. Worker co 5 minut pyta sieć o listę i zapisuje ją w KV, a przeglądarka dodatkowo bierze ją od serwera, z którym rozmawia. Gdy nikt nie odpowiada, zostaje ostatnia znana lista.

**Gdy Cloudflare nie działa**, ten sam panel jest na każdym serwerze: `https://node1.cloud.example.com/-/panel/`, a w VPN na porcie 7772. Zapisz te adresy.

`[panel] site` wystawia logowanie do panelu w internecie, więc włącz 2FA na każdym koncie. Gdy reverse proxy stoi na innej maszynie niż junk-cloud, zaufaj jej w kreatorze (krok Sprawdzenie) albo wpisz jej IP w `[node] proxies`; inaczej limit nieudanych logowań potraktuje wszystkich jak jeden adres.

## Porty

Host w `listen` decyduje, kto się połączy: adres VPN, `127.0.0.1` (tylko ten serwer) albo `0.0.0.0` (wszyscy). Kilka adresów rozdziel przecinkiem: `"127.0.0.1:7772, 10.8.0.1:7772"`. Pusty `listen` wyłącza usługę.

| Usługa | Port TCP | Sekcja | Szyfrowanie | Internet? |
|---|---|---|---|---|
| S3 | 7771 | `[s3]` | przez `tls_cert` lub reverse proxy | tak, z HTTPS |
| Panel | 7772 | `[panel]` | jak wyżej | nie trzeba: z `site` działa też pod adresem S3 |
| Sieć serwerów | 7773 | `[cluster]` | zawsze, wzajemny TLS 1.3 | nie trzeba: działa też przez 443 |
| HTTPS z kreatora | 443 | (panel) | Let's Encrypt | tak |
| WebDAV | 7774, a z internetu 443 | `[webdav]` | przez `tls_cert` lub reverse proxy | nie trzeba: działa też pod adresem S3 |
| SFTP | 7775 | `[sftp]` | zawsze | tak |
| Samba | 445 | `[smb]` | tylko podpisy, bez szyfrowania | nie: przyjmuje tylko sieci prywatne |

Nowa instalacja wystawia usługi na `127.0.0.1` i na adresach zaznaczonych w kreatorze. Port 7773 przydaje się tylko w VPN lub sieci lokalnej.

### Synchronizacja przez VPN

```toml
[cluster]                         # serwer, do którego łączą się inni
listen = "10.8.0.1:7773"
advertise = ["10.8.0.1:7773"]     # adresy widoczne dla innych, próbowane po kolei

[cluster.peers]                   # wymuszony adres innego serwera
"frankfurt" = "10.8.0.2:7773"
```

### HTTPS dla S3

Gdy port 443 jest wolny, włącz HTTPS w kreatorze: certyfikat pobierze się i odnowi sam, bez portu 80. Gdy zajmuje go nginx, dodaj w bloku `server` domeny z certyfikatem:

```nginx
location / {
    proxy_pass http://127.0.0.1:7771;
    proxy_http_version 1.1;
    proxy_set_header Host $http_host;        # bez tego podpisy S3 się nie zgodzą
    proxy_set_header Upgrade $http_upgrade;  # połączenia między serwerami
    proxy_set_header Connection $http_connection;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Real-IP $remote_addr; # limit prób logowania liczy się od adresu klienta
    client_max_body_size 0;                  # duże pliki
    proxy_request_buffering off;
    proxy_buffering off;
    proxy_read_timeout 1h;
    proxy_send_timeout 1h;
}
```

W Nginx Proxy Manager włącz „Websockets Support”, a resztę wpisz w Advanced; gotowy tekst daje kreator. Potem sprawdź domenę w kreatorze albo dodaj ją przez Serwery → Domena i adresy. Panel wystawisz tak samo, z portem 7772; tylko z 2FA na każdym koncie. Bez nginx ustaw `tls_cert` i `tls_key`; odnowiony certyfikat wczyta się bez restartu.

## Awarie

| Co się stało | Co robi junk-cloud | Co robisz Ty |
|---|---|---|
| Dysk nie odpowiada | czyta z innej kopii, zapisuje dalej, po powrocie uzupełnia braki | nic |
| Dysk zginął na dobre | czeka | Dyski → Zmień → Stan: Martwy, potem wskaż inny dysk w bucketach |
| Padł jeden serwer | reszta działa dalej, bez jego lokalnych dysków | przełóż dysk i użyj „Przejmij dysk” albo oznacz go jako martwy |
| Padły **wszystkie** serwery | | `sudo ./install.sh recover nowy /ścieżka/plik.jckit` na czystym serwerze |
| Zapomniane hasło lub telefon z 2FA (bez passkeya) | | zatrzymaj usługę i uruchom `junk-cloud passwd -user admin` jako użytkownik `junkcloud` |

Krok po kroku: [awarie i odzyskiwanie](docs/awarie.md), a w panelu Dokumentacja → Awarie i odzyskiwanie (dla administratora).

`recover` jest tylko na wypadek utraty wszystkich serwerów. Jeśli choć jeden działa, użyj `join`.

## Ograniczenia

- Małe pliki (do 4 MiB) jadą na FileJump w paczkach, więc kopia może tam dotrzeć do 45 s później. Do tego czasu chroni je cache i pozostałe kopie.
- Plik wysyłany przez S3 w częściach trzeba dokończyć na tym samym serwerze, na którym go zaczęto.
- Równoczesny zapis tego samego pliku na dwóch serwerach: wygrywa nowszy, a drugi zostaje jako stara wersja do końca karencji.
- Limity zapytań i prędkości dzielą się po równo między działające serwery, także te, które akurat nic nie wysyłają.
- Gdy padną naraz wszystkie serwery, nikt nie wyśle powiadomienia. Dodaj zewnętrzny monitoring adresu `/-/health` panelu.
- Nieudane logowania: po 5 błędach z jednego adresu IP kolejna próba dopiero po 10 s, potem po dwa razy dłuższej przerwie, najwyżej po 15 min. Po 5 błędach na jedno konto panelu, nawet z różnych adresów, przerwa rośnie od 5 s do 1 min; nie dotyczy adresu, z którego to konto już się logowało, ani passkeya. SFTP, FTP i WebDAV mają wspólny limit na adres IP. Liczniki są osobne na każdym serwerze i znikają po restarcie.
- Zmiana adresu lub szyfrowania dysku FTP, SFTP, Samba i bunny.net wymaga ponownego wpisania hasła, żeby zapisane nie trafiło pod obcy adres.
- Odłączony serwer nadal zna klucz sieci. Po włamaniu zmień dane dostępowe u dostawców i przenieś dane do nowej sieci.
- Daty i prawa plików ustawiane przez klienta SFTP lub Samby są pomijane.
- Bez wersjonowania S3, ACL i polityk bucketów w API. Buckety tworzy się w panelu.

## Dla programisty

```sh
make test        # bez sieci
make test-live   # używa kont z .env (wzór: .env.example); pisze tylko w folderze i buckecie testowym
```

| Pakiet | Rola |
|---|---|
| `internal/provider` | sterowniki dysków, limity, wykrywanie awarii |
| `internal/engine` | kawałki, kopie, cache, naprawa, paczki, sprzątanie |
| `internal/cluster` | połączenia i synchronizacja serwerów |
| `internal/store` | baza SQLite z replikowanymi rekordami |
| `internal/vault` | skarbiec: strona komputera znajomego |
| `internal/s3api`, `internal/dav`, `internal/gate`, `internal/smb` | S3 i linki, WebDAV, SFTP, Samba |
| `internal/nodes` | adresy usług i sprawdzanie domen |
| `internal/dns` | rekordy w Cloudflare |
| `internal/panel` | panel i jego API |
| `deploy/cloudflare` | Worker strony panelu: lista serwerów w KV |
| `clients/junkcloud.js` | wybór najszybszego serwera po stronie aplikacji |

Nowy typ dysku to jeden plik z interfejsem `provider.Driver`, który przechodzi `provider.Contract`. Założenia projektu: [KONCEPT.md](KONCEPT.md).
