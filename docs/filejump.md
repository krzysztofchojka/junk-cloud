# FileJump: wyniki testów na żywo

Pomiary z 2026-12-24, z jednego VPS-a w Europie, pojedyncze próby. Prędkości mogą zależeć od planu, trasy i pory dnia.

## Co działa

| Operacja | Wynik |
|---|---|
| REST: wysłanie zwykłe i przez `uploads.` | działa, 201 |
| REST: pobranie | JSON z podpisanym linkiem do `s3.eu-west-3.idrivee2.com`, sumy zgodne |
| `Range` przez podpisany link i przez WebDAV | działa, 206 |
| Plik z REST widoczny w WebDAV i odwrotnie | tak, od razu |
| WebDAV `DELETE` | 0,1 s, **omija kosz** |
| REST `DELETE /files/{id}` | przenosi do kosza |
| REST `DELETE /trash/{id}` | **zawiesza się**: 2 próby, brak odpowiedzi po 60 i 150 s, plik zostaje |

## Prędkości

| Operacja | MiB/s |
|---|---|
| Pobranie 32 MiB przez podpisany link | 49 |
| Pobranie 32 MiB przez WebDAV | 0,3 |
| Wysłanie 32 MiB: `uploads.` / WebDAV, 1 połączenie | 0,4 / 0,7 |
| Wysłanie WebDAV, kawałki 4 MiB, 1 / 4 / 8 / 16 połączeń | 0,3 / 1,3 / 2,1 / 1,8 |
| Wysłanie `uploads.`, kawałki 4 MiB, 8 / 16 połączeń | 1,1 / 2,0 |

Przy 2 MiB/s wysłanie 100 GB trwa ok. 13 godzin.

Prędkość zmienia się z dnia na dzień. 24.12.2026 ok. 11:45 UTC jedno połączenie dawało 0,1–0,25 MiB/s i nie kończyło 4 MB w 40 s, a wysyłanie na MinIO z tej samej maszyny szło 20 MiB/s. Pomiar można powtórzyć: `JC_LIVE=1 JC_SPEED=1 go test -run Speed -v ./internal/provider`.

**Wysyłanie bezpośrednio do magazynu** (jak ich zmodyfikowany rclone) sprawdzone na porcie 8443 z nagłówkiem `Expect: 100-continue`: serwer przyjął pliki zwykłą drogą i nie wskazał magazynu. 8 × 8 MiB dało 1,5 MiB/s, więc zostajemy przy zwykłym wysyłaniu. Nie podszywamy się pod ich klienta.

**Pakowanie:** 150 plików po 20–320 KB zmieściło się w 2 obiektach. Odczyt wszystkich z drugiego serwera trwał 11 s, treść zgodna 150/150.

## Limity

- Nagłówek `x-ratelimit-limit: 600` w sprawdzonych zapytaniach REST; dokumentacja podaje 60/min (pobrania 100/min). Okno czasu nie jest podane w nagłówkach. Limitu celowo nie przekraczaliśmy.
- Wysyłanie i WebDAV nie zwracały tych nagłówków.
- `/auth/usage` nie zmieniło się po wysłaniu i skasowaniu ok. 66 MiB. Nie wiadomo, czy kosz się nie liczy, czy wartość odświeża się z opóźnieniem.

## Wnioski dla sterownika

1. **Pobieranie:** REST z podpisanym linkiem, WebDAV jako zapas.
2. **Wysyłanie:** ok. 8 połączeń naraz; WebDAV lub `uploads.`, zależnie od pomiarów.
3. **Usuwanie:** wyłącznie WebDAV. Adresów kosza sterownik nie używa.
   FileJump pozwala na kilka plików o tej samej nazwie, więc usuwanie powtarzamy aż do 404.
4. WebDAV jest więc potrzebny od pierwszej wersji, nie dopiero w etapie 3.
5. Lista kosza ma 20 wpisów na stronę, a wpis ma własne `id` (plik jest w `item_id`).

## Jeszcze do sprawdzenia

- WebDAV w częściach (Nextcloud).
- Zakres limitu (token, konto, IP), zachowanie przy `429`, maksymalny rozmiar pliku, regulamin.
