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

W kreatorze wybiera **Udostępnij dysk znajomemu**, wkleja zaproszenie, wskazuje folder i podaje limit miejsca. Folder musi należeć do usługi: `sudo chown junkcloud: /mnt/dysk` (exFAT i NTFS: [patrz niżej](#dysk-usb-z-exfat-lub-ntfs)). Na routerze nic nie ustawia, bo program sam łączy się na zewnątrz przez port 443. Publiczny adres IP niczego nie zmienia.

Na Macu komenda jest bez `sudo`, a skarbiec działa, dopóki otwarte jest okno terminala.

Panel skarbca jest na tym komputerze pod `http://127.0.0.1:7772`. Zapomniane hasło: zatrzymaj usługę i uruchom `junk-cloud passwd` jako użytkownik `junkcloud`.

### Kolejne dyski

Panel skarbca → **Dodaj dysk**: nazwa, folder i limit miejsca. Nowe zaproszenie nie jest potrzebne, bo sieć zna już ten komputer. Dysk od razu pojawia się u Ciebie jako „nazwa skarbca: nazwa dysku”, a jeśli skarbiec należy do konta znajomego, także na tym koncie. Dopóki nikt nie doda go do bucketu, nic na niego nie trafia.

- Jeden skarbiec może mieć 8 dysków. Folder na dysku, który jest już udostępniony, zostanie odrzucony, bo awaria zabrałaby obie kopie.
- Każdy dysk ma osobny limit i stan. Awaria jednego nie zatrzymuje pozostałych. Wyłączenie komputera zatrzymuje wszystkie, więc dwie kopie na jednym komputerze nie zastąpią kopii gdzie indziej.
- **Wycofaj** usuwa pusty dysk od razu. Dysk z danymi przestaje przyjmować nowe, a Ty dostajesz wpis w dzienniku: usuń go z bucketów i poczekaj, aż dane się przeniosą.

Wymaga wersji 1.1.0 u znajomego i na serwerach.

### Dysk USB z exFAT lub NTFS

Te systemy plików nie pamiętają właściciela, więc `chown` nic nie da. Prawa ustala się przy montowaniu. UUID dysku pokaże `lsblk -f`:

```sh
P=/mnt/backup; U=1234-ABCD; T=exfat      # folder, UUID i typ: exfat albo ntfs3
sudo umount /dev/disk/by-uuid/$U 2>/dev/null
sudo mkdir -p $P
echo "UUID=$U $P $T uid=$(id -u junkcloud),gid=$(id -g),umask=0007,nofail 0 0" | sudo tee -a /etc/fstab
sudo systemctl daemon-reload && sudo mount $P
```

Dysk montuje się wtedy sam po każdym starcie, a pisać mogą na nim junk-cloud i Ty. Jeśli ma służyć tylko do junk-cloud, lepszy jest ext4: exFAT nie ma dziennika i źle znosi zanik prądu.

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
