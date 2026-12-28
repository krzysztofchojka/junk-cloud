# junk-cloud: awarie i odzyskiwanie

## Zanim coś padnie

**Pobierz tę instrukcję** przyciskiem wyżej i trzymaj ją poza serwerami: gdy padną wszystkie, nie otworzysz jej w panelu.

### Co zapisać

| Co | Skąd wziąć | Gdzie trzymać |
|---|---|---|
| **Zestaw ratunkowy** (`junk-cloud-ratunkowy.jckit`) | Dostęp → Pobierz zestaw ratunkowy | poza tymi serwerami i poza bucketami junk-cloud, najlepiej w dwóch miejscach |
| **Hasło zestawu** | wymyślasz je przy pobieraniu | menedżer haseł, nie obok pliku |
| Hasło administratora i kody zapasowe 2FA | Dostęp | menedżer haseł |
| Dostęp SSH do serwerów, panelu DNS i kont u dostawców dysków | dostawcy | menedżer haseł |

W zestawie są klucz szyfrujący sieci i dane dostępowe do dysków. Bez niego zaszyfrowanych danych nie odczyta nikt. Kto ma plik i hasło, odczyta wszystko.

**Pobierz zestaw ponownie** po dodaniu dysku i po każdej zmianie hasła lub klucza u dostawcy. Panel przypomni tylko o nowych dyskach. Wystarczy trzymać najnowszy.

### Czego zestaw nie uratuje

- **Plików, których jedyna kopia leżała na utraconym dysku.** Zestaw to klucze, a nie dane. Ważne buckety trzymaj w dwóch kopiach, na dyskach z różnych miejsc.
- **Zmian od ostatniej kopii bazy.** Lista plików i ustawienia trafiają zaszyfrowane na dyski co godzinę, jeśli coś się zmieniło. Skarbce znajomych jej nie dostają.
- **Sieci, w której nie ma żadnego dostępnego dysku.** Gdy wszystkie dyski to foldery na serwerach, które przepadły, nie ma skąd odtworzyć bazy. Miej co najmniej jeden dysk sieciowy, na przykład S3.

### Co sprawdzać raz na jakiś czas

- Dostęp → Klucze ratunkowe: data zestawu i ostatniej kopii bazy na dyskach.
- Czy plik zestawu jest tam, gdzie myślisz, i czy pamiętasz jego hasło.
- Czy ważne buckety mają dwie pełne kopie.

## Co się stało?

| Sytuacja | Co robi sieć | Co robisz Ty |
|---|---|---|
| Dysk albo serwer padł, ale wróci | czyta z innych kopii, a braki uzupełni po powrocie | nic |
| Dysk zginął na zawsze | czeka na niego | [wymień dysk](#wymiana-dysku) |
| Serwer przepadł, działa co najmniej jeden inny | działa dalej, bez jego lokalnych dysków | [wymień serwer](#wymiana-serwera) |
| Przepadły wszystkie serwery | nic nie działa, dane na dyskach sieciowych leżą bezpiecznie | [odtwórz sieć](#przepadła-cała-sieć) |
| Nie możesz się zalogować | | [odzyskaj konto](#zapomniane-hasło-albo-2fa) |

**Najpierw sprawdź, czy serwer na pewno nie wróci.** Restart u dostawcy jest prostszy od odbudowy i niczego nie traci:

```sh
systemctl status junk-cloud
journalctl -u junk-cloud -n 50 --no-pager
```

## Wymiana dysku

1. Dodaj nowy dysk: Dyski → Dodaj dysk.
2. Stary oznacz jako stracony: Dyski → Zmień → Limity i stan → Stan: **Martwy**.
3. W każdym buckecie, który go używał: Buckety → Zmień i wstaw nowy dysk w to samo miejsce. Kopie odbudują się w tle.
4. Pobierz nowy zestaw ratunkowy.

Pliki, które leżały tylko na straconym dysku, przepadły.

## Wymiana serwera

Pozostałe serwery mają całą bazę i klucze, więc **nie używaj tu zestawu ratunkowego**.

1. **Odłącz stary:** Serwery → Odłącz. Jeśli mógł wpaść w obce ręce, zmień też hasła i klucze u dostawców dysków, bo je znał.
2. **Postaw nowy:** na czystym systemie uruchom instalator i wybierz „Dołącz do istniejącej sieci”. Potrzebne jest konto administratora z 2FA albo token z Serwery → Dodaj serwer.

```sh
curl -fsSL https://github.com/krzysztofchojka/junk-cloud/releases/latest/download/get.sh | sudo sh
```

3. **Dyski lokalne starego serwera:**

- Dysk ocalał: przełóż go do nowego serwera, zamontuj, oddaj usłudze (`sudo chown -R junkcloud: /mnt/dysk`), a w panelu tego serwera wybierz Dyski → Zmień → **Przejmij dysk**.
- Dysk przepadł: [wymień go](#wymiana-dysku).

4. **Domena:** w kreatorze nowego serwera podaj domenę starego. Aplikacje, które jej używają, zadziałają bez zmian.

## Przepadła cała sieć

Potrzebujesz pliku zestawu i jego hasła. Wrócą konta, klucze S3, buckety i lista plików z ostatniej kopii bazy. **Rób to tylko, gdy nie działa żaden serwer.** Jeśli działa choć jeden, użyj [wymiany serwera](#wymiana-serwera).

**1. Skopiuj zestaw** na czysty serwer z Ubuntu lub Debianem:

```sh
scp junk-cloud-ratunkowy.jckit UZYTKOWNIK@ADRES-SERWERA:/tmp/
```

**2. Odtwórz sieć.** Podaj nową nazwę serwera i pełną ścieżkę do pliku. Program zapyta o hasło zestawu, sprawdzi wszystkie dyski i weźmie najnowszą kopię bazy:

```sh
curl -fsSL https://github.com/krzysztofchojka/junk-cloud/releases/latest/download/get.sh \
  | sudo sh -s recover nowy /tmp/junk-cloud-ratunkowy.jckit
```

Przy niedostępnych dyskach wypisze błąd i pójdzie dalej. Wystarczy jeden, na którym jest kopia bazy.

Gdy się uda, usuń zestaw z serwera:

```sh
shred -u /tmp/junk-cloud-ratunkowy.jckit
```

**3. Zaloguj się** dawnym kontem, hasłem i kodem 2FA. Panel słucha na razie tylko na tym serwerze, więc otwórz tunel ze swojego komputera i wejdź na `http://127.0.0.1:7772`:

```sh
ssh -L 7772:127.0.0.1:7772 UZYTKOWNIK@ADRES-SERWERA
```

Passkey zadziała dopiero pod dawną domeną.

**4. Domena i HTTPS:** Serwery → Kreator serwera. Podaj domenę jednego ze starych serwerów, żeby aplikacje połączyły się bez zmian.

**5. Panel na Cloudflare**, jeśli go używasz: wpisz jego adres w `/etc/junk-cloud/config.toml` i uruchom usługę ponownie. Gdy zmieniły się domeny serwerów, wdróż też stronę jeszcze raz.

```toml
[panel]
site = "https://cloud.example.com"
```

**6. Uporządkuj sieć:**

- Serwery → Odłącz przy każdym starym serwerze.
- Dyski lokalne starych serwerów: ocalałe przejmij, stracone oznacz jako martwe, jak przy [wymianie serwera](#wymiana-serwera).
- Skarbce znajomych: wyślij każdemu nowe zaproszenie (Serwery → Nowe zaproszenie). Dane na nich zostają.
- Dołącz kolejne serwery i pobierz nowy zestaw ratunkowy.

### Jeśli trzymasz tu backupy junk-db

Najpierw odtwórz junk-cloud do punktu 4. Dopiero potem junk-db z jego klucza ratunkowego: znajdzie backupy pod tym samym adresem i z tymi samymi kluczami S3.

## Zapomniane hasło albo 2FA

Zaloguj się passkeyem albo kodem zapasowym. Jeśli nie masz żadnego z nich, na dowolnym serwerze sieci:

```sh
sudo systemctl stop junk-cloud
sudo -u junkcloud junk-cloud passwd -user admin
sudo systemctl start junk-cloud
```

Polecenie ustawia nowe hasło i usuwa z konta 2FA oraz passkeye, więc od razu dodaj je na nowo. Zmiana sama trafi na pozostałe serwery.

## Panel nie działa, a serwery tak

Ten sam panel jest na każdym serwerze z włączoną wspólną stroną: `https://node1.cloud.example.com/-/panel/`. Zapisz te adresy zawczasu.
