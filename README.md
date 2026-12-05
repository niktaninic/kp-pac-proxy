# kp-pac-proxy

Proxy z cache dla treści PAC3 (tekstury, modele, dźwięki) na serwerze Kernel Panic.

Gracze wklejają do PAC linki z Dropboxa, Google Drive, Discorda itp. Każdy gracz, który widzi strój, pobiera plik
osobno, więc popularne linki po kilku dniach dostają limit (Dropbox blokuje pobieranie). Proxy pobiera plik raz,
trzyma go na dysku i serwuje wszystkim.

```
GET|HEAD /?url=<zakodowany url>
GET      /healthz
```

- Domyślnie (`ALLOW_HOSTS=*`) cache'owany jest każdy publiczny host. Lista domen ogranicza cache do nich, a inne adresy
  dostają `302` na oryginał.
- Gdy źródło zwraca błąd (np. 429 od Dropboxa), proxy serwuje starą kopię z cache.
- Pliki większe niż `MAX_FILE_MB` dostają `302` na oryginał.
- Połączenia tylko na publiczne adresy IP (także po przekierowaniach), więc nie da się nim sięgnąć do sieci lokalnej.
- Limit nowych pobrań na IP (`FETCH_RATE` na minutę). Trafienia w cache nie mają limitu.
- Obsługuje `HEAD` i `Range` (PAC sprawdza rozmiar pliku) oraz CORS (webaudio PAC pobiera przez XHR ze strony CEF).
- Cache: `CACHE_DIR/<2 znaki>/<sha256(url)>` + `.json` z typem treści. Wpis jest świeży przez `TTL`, potem pobierany
  ponownie. Usuwane są wpisy nieużywane dłużej niż `MAX_IDLE` i najdawniej używane, gdy cache przekroczy `MAX_CACHE_MB`.

## Konfiguracja (zmienne środowiskowe)

| Zmienna | Domyślnie |
|---|---|
| `LISTEN` | `127.0.0.1:8736` (w obrazie `0.0.0.0:8736`) |
| `CACHE_DIR` | `./cache` (w obrazie `/cache`) |
| `MAX_FILE_MB` | `128` |
| `MAX_CACHE_MB` | `10240` |
| `TTL` | `168h` |
| `MAX_IDLE` | `720h` |
| `FETCH_RATE` | `30` |
| `ALLOW_HOSTS` | `*` (albo lista domen, dopasowanie domeny i subdomen) |
| `USER_AGENT` | `kp-pac-proxy/1.0` |

## Uruchomienie

```
docker build --network host -t kp-pac-proxy:latest .   # vet + testy + build
docker compose up -d
curl 127.0.0.1:8736/healthz
```

nginx: `location /pac/ { proxy_pass http://127.0.0.1:8736/; ... }`, a w GMod `sv_pac_proxy_url "https://<host>/pac/"`.
Po stronie PAC: fork niktaninic/pac3, gałąź `feat/proxy` (`pac.ProxyUrl`, klient może wyłączyć przez `pac_proxy_enable 0`).

Testy bez Go na hoście:

```
docker run --rm --network host -v "$PWD":/src -w /src golang:1.23-alpine go test -v ./...
```
