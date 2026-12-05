# Benchmark kp-pac-proxy (2026-12-05)

Produkcyjna maszyna Kernel Panic (18 rdzeni, Debian 13), działający serwer GMod z graczami online. Zapytania przez
`https://kernel.nikt.cloud/pac/` (nginx 1.26 + TLS → kontener). Narzędzie: hey v0.1.4. Klient na tej samej maszynie,
więc to wydajność nginx + proxy, nie łącza (dla graczy limitem jest łącze serwera).

## Pliki z cache (seria 12 s)

| Plik | Naraz | Zapytań/s | GB/s | Średnio | p95 | p99 | Odpowiedzi | Błędy |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 7 KB | 50 | 17 820 | 0,13 | 2,8 ms | 8,2 ms | 12,3 ms | 213 911 | 0 |
| 1 MB | 20 | 2 739 | 2,87 | 7,3 ms | 12,1 ms | 14,3 ms | 32 876 | 0 |
| 10 MB | 10 | 494 | 5,19 | 20,2 ms | 40,3 ms | 42,6 ms | 5 941 | 0 |

RAM proxy pod obciążeniem: 22–28 MB.

## Pierwsze pobranie (curl, pliki proof.ovh.net, za każdym razem nowy adres)

| Plik | Bezpośrednio | Pierwsze przez proxy | Z cache proxy |
|---|---:|---:|---:|
| 1 MB | 0,321 s | 0,348 s | 0,021 s |
| 10 MB | 0,450 s | 0,211 s | 0,033 s |
| 100 MB | 1,319 s | 1,236 s | 0,135 s |

## Pozostałe

- 20 równoczesnych próśb o nowy plik 10 MB: 1 pobranie ze źródła, 20 × 200 (~0,56 s).
- Plik 1 GB (ponad limit 128 MB): 302 na oryginał w 0,055 s.
- HEAD 200 z Content-Length, Range 206, If-None-Match 304, OPTIONS 204 (CORS), POST 403.
- SSRF: 127.0.0.1, 10.0.0.1, 169.254.169.254, localhost → 502.
- 7 testów jednostkowych Go przechodzi (`docker build` uruchamia vet + testy).
