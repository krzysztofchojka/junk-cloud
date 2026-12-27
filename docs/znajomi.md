# Znajomi: ich dysk u Ciebie, ich miejsce u Ciebie

Dwie niezależne rzeczy. Możesz użyć jednej albo obu:

- **Skarbiec:** znajomy udostępnia Twojej sieci dysk. Nie widzi, co na nim leży.
- **Konto znajomego:** znajomy tworzy własne buckety na dyskach, które mu wskażesz. Nie widzi Twoich.

> Najpierw zaktualizuj wszystkie swoje serwery do wersji 0.8.0. Starszy serwer odrzuci skarbiec i logowanie znajomego, ale nie pilnuje limitów miejsca przy zapisie jego kluczem.

## Skarbiec

### Zaproszenie

1. Panel → Serwery → **Zaproś znajomego z dyskiem**, podaj nazwę dysku.
2. Wyślij znajomemu gotową wiadomość. Zaproszenie działa raz, przez tydzień.
3. Gdy znajomy skończy instalację, dysk sam pojawi się na liście. Dodaj go do bucketu jako kolejną kopię (Buckety → Zmień).

Potrzebujesz co najmniej jednego serwera z domeną i HTTPS. Bez niego zaproszenie działa tylko w Twojej sieci lokalnej lub VPN.

### Instalacja u znajomego

```sh
curl -fsSL https://github.com/krzysztofchojka/junk-cloud/releases/latest/download/get.sh | sudo sh
```

W kreatorze wybiera **Udostępnij dysk znajomemu**, wkleja zaproszenie, wskazuje folder i podaje limit miejsca. Folder musi należeć do usługi: `sudo chown junkcloud: /mnt/dysk`, a w `/home` nie zadziała. Na routerze nic nie ustawia, bo program sam łączy się na zewnątrz przez port 443. Publiczny adres IP niczego nie zmienia.

Na Macu komenda jest bez `sudo`, a skarbiec działa, dopóki otwarte jest okno terminala.

Panel skarbca jest na tym komputerze pod `http://127.0.0.1:7772`. Zapomniane hasło: zatrzymaj usługę i uruchom `junk-cloud passwd` jako użytkownik `junkcloud`.

### Aktualizacje

Program u znajomego aktualizujesz ze swojego panelu: Serwery → Skarbce znajomych → **Aktualizuj**. Działa też za NAT-em, a znajomy nic nie robi. Przejdzie tylko nowsze wydanie z podpisem autora, więc nie da się w ten sposób uruchomić u niego niczego innego. Gdy nowa wersja nie wstanie albo nie połączy się z siecią, komputer sam wraca do poprzedniej. Paczka po instalacji znika.

Znajomy może to wyłączyć w swoim panelu (**Wyłącz zdalne aktualizacje**). Wtedy instaluje je sam, komendą powyżej z `sh -s update` na końcu.

### Gdy jeden z Twoich serwerów padnie

Skarbiec jest połączony ze wszystkimi serwerami z publicznym HTTPS naraz, więc po awarii jednego pozostałe korzystają z dysku dalej, bez przełączania. Nowe serwery poznaje sam. Gdy padną wszystkie, próbuje połączyć się co kilka sekund.

### Kto co widzi

| | Znajomy | Ty |
|---|---|---|
| Zajęte miejsce, ruch, liczba kawałków | tak | tak |
| Adresy serwerów sieci | tylko publiczne | tak |
| Adres IP komputera znajomego | tak | tak |
| Nazwy plików i bucketów, treść, klucze | **nie** | tak |
| Inne dyski, konta, dane dostawców | **nie** | tak |
| Reszta plików na komputerze znajomego | tak | **nie** |

Pilnują tego Twoje serwery, więc zmieniony program u znajomego nic nie da. Z kawałków da się odczytać tylko ich wielkość i czas zapisu.

- Skarbiec przyjmuje tylko **szyfrowane** buckety i nigdy nie jest **jedyną** kopią. Kopia bazy sieci też tam nie trafia.
- Znajomy może w każdej chwili skasować dane albo wyłączyć komputer. Tracisz wtedy tylko dodatkową kopię.

### Limity i rozstanie

Znajomy zmienia limit miejsca i prędkości, wstrzymuje skarbiec i wybiera **Chcę zakończyć**. Skarbiec przestaje wtedy przyjmować dane, a Ty dostajesz wpis w dzienniku. Usuń ten dysk z bucketów, poczekaj, aż licznik kawałków u znajomego spadnie do zera, i usuń dysk w panelu.

**Odłącz** odcina skarbiec od razu. Zaszyfrowane kawałki zostają u znajomego w folderze `junk-cloud-skarbiec`, dopóki ich nie skasuje. Ten sam komputer wraca przez **Zaproś ponownie**, z zachowaniem danych.

## Konto znajomego

Serwery → przy skarbcu **Konto**. Bez skarbca: Dostęp → Nowe konto → rola **Znajomy**.

Każdy dysk ma osobny przełącznik i limit miejsca:

| Ustawienie | Skutek |
|---|---|
| Dysk odznaczony | znajomy go nie widzi. Jeśli ma tam już dane, może je pobrać, ale nie dopisze nowych |
| Dysk zaznaczony, limit 100 GB | tworzy na nim buckety i kopie, razem do 100 GB |
| „To jego skarbiec” | limit nie jest wymagany, a bucket może leżeć tylko tam |

Znajomy loguje się do tego samego panelu i widzi wyłącznie swoje buckety, pliki, linki i dostępy (S3, SFTP, Samba, WebDAV), nazwy przyznanych mu dysków oraz publiczne adresy serwerów i adres Samby, jeśli jest włączona. Nie zobaczy, co jeszcze jest na tych dyskach ani ile. Nazwy jego bucketów zaczynają się od nazwy konta, np. `jan-foto`.

- **Limit** liczy to, co naprawdę zajmuje dysk: także stare wersje, usunięte pliki do końca karencji i przerwane wysyłki (do doby). Gdy znajomy wysyła naraz przez kilka serwerów, limit może zostać na chwilę przekroczony.
- **Każda kopia liczy się osobno:** plik 1 GB w dwóch kopiach zajmuje 1 GB na każdym z dwóch dysków.
- **Zablokowanie konta** wyłącza też jego klucze i linki. Konto da się usunąć dopiero po usunięciu jego bucketów.
- **Ty jako administrator** możesz odczytać pliki znajomego, bo klucze są na Twoich serwerach. Panel mówi mu o tym i radzi szyfrować poufne rzeczy u siebie, na przykład przez `rclone crypt`.
- Znajomy korzysta z łącza i cache Twoich serwerów.

Rola **Podgląd** to co innego: widzi nazwy wszystkich bucketów, plików i dysków. Nie dawaj jej znajomym.
