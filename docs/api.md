# Dokumentacja

## Zacznij tutaj

Od administratora dostajesz cztery rzeczy: **endpoint** (adres serwera, np. `https://node2.example.com`), **access key**, **secret key** i **nazwę bucketu**. Adres tej strony to panel, a nie endpoint plików.

Do plików służy standardowe S3, więc zadziała dowolny program lub biblioteka S3. Ustaw region `us-east-1` i adresowanie path-style (`https://serwer/bucket`, a nie `https://bucket.serwer`).

Przykład z rclone:

```sh
rclone config create junk s3 provider=Other endpoint=https://node2.example.com \
  region=us-east-1 force_path_style=true access_key_id=KEY secret_access_key=SECRET

rclone copy film.mp4 junk:filmy/          # wyślij
rclone ls junk:filmy                      # lista
rclone copy junk:filmy/film.mp4 .         # pobierz
```

Przykład w JavaScripcie (`@aws-sdk/client-s3`):

```js
const s3 = new S3Client({
  endpoint: 'https://node2.example.com', region: 'us-east-1', forcePathStyle: true,
  credentials: {accessKeyId: KEY, secretAccessKey: SECRET},
});
```

### Co obsługuje S3

| Działa | Nie działa |
|---|---|
| pobieranie, także fragmentów (`Range`), wysyłanie, kopiowanie, usuwanie | tworzenie i usuwanie bucketów (robi się to w panelu) |
| listowanie, wysyłanie w częściach, linki podpisane | wersjonowanie, ACL, polityki, tagi |
| zapytania wprost ze strony (CORS) | |

Wysyłanie w częściach trzeba skończyć na tym samym serwerze, na którym się zaczęło.

**`If-None-Match` i `If-Match` to nie blokada dla całej sieci.** Na jednym serwerze z kilku równoczesnych „utwórz, jeśli nie ma” udaje się dokładnie jedno. Dwa różne serwery mogą jednak przyjąć taki zapis oba, a zostanie późniejszy. Jeśli używasz tego jako blokady, kieruj wszystkie takie zapisy do jednego serwera albo trzymaj blokadę w bazie danych.

### SFTP, Samba i WebDAV

Działają tylko dla bucketów, które administrator tak wystawił. Dostęp jest do jednej usługi, wybranej przy tworzeniu. Login to access key, hasło to secret key, a bucket jest folderem. Samba działa tylko w sieci lokalnej lub VPN.

```sh
sftp -P 7775 KEY@node2.example.com
```

## Lista serwerów

Gdy panel działa na Cloudflare, pod jego adresem jest publiczna lista serwerów. Odpowiada także wtedy, gdy część serwerów nie działa, i nie wymaga klucza:

```sh
curl https://cloud.example.com/nodes.json
```

```json
{"site": "https://cloud.example.com", "updated": "2026-12-26T20:00:00.000Z", "revoked": [], "nodes": [{
  "id": "0788…", "name": "node2", "location": "Warszawa", "online": true,
  "s3": "https://node2.example.com", "api": "https://node2.example.com/-/panel/"}]}
```

- `s3`: endpoint dla aplikacji. Są tu tylko adresy z internetu; pola `webdav` i `sftp` pojawiają się, gdy administrator je ustawił.
- `online`: stan sprzed najwyżej kilku minut, więc i tak sprawdź serwer przez `/-/ping`.
- `api`: panel tego serwera, aplikacje go nie potrzebują.
- Tę samą listę, na żywo, podaje każdy serwer pod `/-/v1/nodes`.

Zapamiętaj listę w aplikacji i odświeżaj co kilka godzin. Wtedy wystarczy jej jeden działający serwer, nawet gdy strona jest niedostępna.

## API: który serwer jest najszybszy

Każdy serwer zna wszystkie pozostałe. Aplikacja pyta dowolny o listę, sama mierzy opóźnienie ze swojego miejsca i korzysta z najlepszego endpointu S3. Pomiar musi zrobić klient, bo serwer nie wie, jak szybkie jest łącze do kogoś innego.

API działa pod `/-/` na porcie S3 i na adresie panelu.

| Zapytanie | Logowanie | Odpowiedź |
|---|---|---|
| `GET /-/ping` | nie | który to serwer; do pomiaru opóźnienia |
| `GET /-/v1/nodes` | nie | publiczna lista serwerów |
| `GET /-/v1/endpoints?bucket=filmy` | klucz S3 | działające serwery i ich adresy |
| `GET /-/v1/speed?size=8388608` | klucz S3 | tyle losowych bajtów (domyślnie 4 MiB, najwyżej 32 MiB) |

Logowanie: Basic (access key i secret key) przez HTTPS lub z sieci prywatnej albo podpis AWS SigV4, także jako link podpisany. Pod adresem strony na Cloudflare działa tylko Basic; podpis wyślij wprost do serwera. Klucz widzi tylko swoje buckety.

```sh
curl -u "$KEY:$SECRET" 'https://cloud.example.com/-/v1/endpoints?bucket=filmy'
```

```json
{"bucket": "filmy", "endpoints": [{
  "node": "0788…", "name": "node2", "location": "Warszawa", "this": false, "local_percent": 100,
  "urls": {
    "s3":   [{"url": "https://node2.example.com", "scope": "public"}, {"url": "http://10.8.0.3:7771", "scope": "private"}],
    "sftp": [{"url": "sftp://node2.example.com:7775", "scope": "public"}]
  }}]}
```

- `local_percent`: jaka część bucketu leży na dyskach tego serwera. Resztę pobiera od dostawców lub innych serwerów, więc pierwszy odczyt trwa dłużej. Od tej wartości zależy kolejność listy.
- `this`: serwer, który odpowiedział.
- `scope: private`: VPN lub sieć lokalna. Spróbuj i pomiń, jeśli nie odpowiada; sprawdź też, czy `/-/ping` zwraca ten sam `node`.
- `webdav` zwykle ma adres `https://…/-/dav` na tym samym porcie co S3.
- SFTP, Samba (`smb`) i WebDAV są na liście tylko wtedy, gdy bucket jest przez nie wystawiony.
- Błędy to JSON z polami `code` i `error`.

### Gotowy klient

[clients/junkcloud.js](../clients/junkcloud.js), bez zależności, dla Node 18+ i przeglądarki:

```js
import {endpoints, nodes, rank} from './junkcloud.js';

const list = await endpoints('https://cloud.example.com', {bucket: 'filmy', key: KEY, secret: SECRET});
const [best] = await rank(list);                                  // po opóźnieniu
// albo po prędkości pobierania:
// const [best] = await rank(list, {speedSize: 8 << 20, key: KEY, secret: SECRET});
console.log(best.name, best.url, best.ms);                        // best.url = endpoint S3

const [any] = await rank(await nodes('https://cloud.example.com')); // bez klucza, z /nodes.json
```

Zapamiętaj wynik na kilka minut, a gdy serwer przestanie odpowiadać, weź następny z listy.

**W przeglądarce** nie umieszczaj sekretu. Listę pobierz na swoim serwerze i przekaż stronie; `rank` klucza nie potrzebuje. Link podpisany jest ważny tylko dla jednego hosta, więc podpisz osobny dla każdego serwera. Strona po HTTPS nie połączy się z adresami `http://`.

`speed` mierzy łącze do serwera, a nie dysk za nim.
