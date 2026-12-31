# watchman-cache

A nginx reverse-proxy cache for [moov/watchman](https://github.com/moov-io/watchman) sanctions list downloads.

Government list endpoints (OFAC, trade.gov/Azure, S3 pre-signed URLs, EU, etc.) are frequently flaky. Large CSV responses are regularly truncated mid-transfer, IPv6 records cause connection failures, and 302 redirects to short-lived S3 URLs cause watchman to bypass any cache and hit the origins directly. The result is repeated "unexpected EOF", "max retries", and fatal "problem during initial download" crashes during startup.

This project fronts watchman with a tightly scoped nginx cache that:

- Speaks the exact URL template mechanism watchman uses (`OFAC_DOWNLOAD_TEMPLATE`, `US_CSL_DOWNLOAD_TEMPLATE`, `US_NON_SDN_DOWNLOAD_TEMPLATE`, etc.)
- Intercepts 302 redirects internally so watchman never sees them
- Applies aggressive buffering, long timeouts, retries, and SNI/Host fixes on the known-problematic paths
- Persists complete responses in a named Docker volume so subsequent restarts are fast cache hits

## Features

- **Exact allow-list** — only the files watchman actually requests are served (no open proxy)
- **302 redirect following** inside nginx (`@follow_redirect`) so the final content is cached under the stable filename for all supported lists
- **Hardened large-file handling** — 512 KiB buffers, 180 s read timeouts, `proxy_next_upstream` retries on the critical paths
- **IPv6 safety** — resolver configured with `ipv6=off` (public DNS with fallback behavior)
- **Long-lived cache** — 48 h freshness on every allow-listed file, 7 d inactive eviction on the cache zone
- **Stale-while-revalidate** + background updates for resilience during origin outages
- **Named volume persistence** — needed for durable caching
- Pure-stdlib Go integration test that validates the full cold-start flow

## Prerequisites

- Docker Engine with Docker Compose v2.17 or later (`docker compose up` needs `--wait` and `--wait-timeout`)
- `make` and `curl`
- Go 1.26.3 or later, only to run `make test` and `make test-short`
- Outbound HTTPS from the cache container to the list origins (see [Offline and restricted networks](#offline-and-restricted-networks))
- Free ports `3000` (cache), `8084` and `9094` (watchman) on the host
- About 55 MB of disk for the default lists and about 105 MB with the UK and UN lists. The cache zone is limited to 1 GB. Sizes are in [Supported Lists](#supported-lists).

## Quick Start

```bash
# 1. Start everything
make up

# 2. Wait for watchman to finish loading lists (30–120 s on a cold cache)
make ping
# → PONG

# 3. Watch cache behavior (MISS → later HITs)
make logs-cache

# 4. Stop the stack. The cache volume is kept.
make down

# Remove containers, the cache volume, and the local image
make teardown
```

The cache listens on **localhost:3000** (easy to match common `http://localhost:3000/%s` examples). Watchman is on the usual 8084/9094 ports.

`make up` starts the cache first and waits for its healthcheck. Then it starts watchman with `--no-deps`. If you do not use `make`, run the same two commands:

```bash
docker compose up -d --build --wait --wait-timeout 60 cache
docker compose up -d --no-deps watchman
```

Do not start both services with one `docker compose up -d --build --wait`. Compose can recreate the cache container and fail its healthcheck before nginx listens.

## Prebuilt image

Tagged releases publish a multi-arch image (`linux/amd64`, `linux/arm64`) that already contains this nginx config, as `moov/watchman-cache` on Docker Hub:

```bash
docker pull moov/watchman-cache:v1.1.1
docker run --rm -p 3000:8080 -v watchman-cache-storage:/var/cache/nginx moov/watchman-cache:v1.1.1
```

To pin the image by digest, use `moov/watchman-cache:v1.1.1@sha256:81582a6e5874a38463debe59b125afe6e0c48b88840d355ca101c816cb84b510`. This is the multi-arch digest of that tag.

`make up` still builds `watchman-cache:local` from this repo. To run a published tag from Compose, set `image:` to that tag and remove the `build:` block. Mount a volume at `/var/cache/nginx` and keep it across deploys. The release workflow also pushes images to GHCR and Quay. Those two registries are not public yet, so pull from Docker Hub.

Renovate updates the tags and the digest in this README when a new release is on Docker Hub. See [Image tags](#image-tags) for what changed in each release.

### Upgrading from v1.0.2 (FinCEN 311 page)

`v1.0.2` and older images can cache a 511-byte HTML meta-refresh stub for `/fincen_311.html`. FinCEN moved the Special Measures page, and the old path now returns this stub instead of the table of actions. The cache keeps the stub for 48 hours. Watchman then fails to start and logs:

```text
problem during initial download: ... loading FinCEN 311 records: parsing FinCEN 311: extracting special measures: no table rows found: page is a meta-refresh to https://www.fincen.gov/resources/statutes-and-regulations/special-measures/
```

`v1.0.3` fetches the new page, but a cache volume that already holds the stub keeps serving it until it is 48 hours old. Updating the image does not clear it. To upgrade:

1. Pull `v1.0.3` or later and recreate the cache container.
2. Check the cached file. The stub is 511 bytes. The real page is about 35 KB:

   ```bash
   curl -s --compressed http://localhost:3000/fincen_311.html | wc -c
   ```

   The cache keeps the gzip response from the origin. `--compressed` decompresses it, so `wc -c` counts the bytes of the page.

3. If the size is 511, delete the cached stub and keep the rest of the cache:

   ```bash
   docker compose exec cache sh -c 'grep -rl "fincen_311.html" /var/cache/nginx/cache | xargs rm -f'
   ```

   Or delete the whole cache volume with `make teardown`. The next start is a cold start for every list.

4. Restart watchman: `docker compose restart watchman`.

Run the `curl` command again. The next request fetches the new page.

## Wiring Watchman to the Cache

Point watchman at the cache using its normal environment variables:

```yaml
services:
  watchman:
    image: moov/watchman:v1.7.1
    environment:
      - INCLUDED_LISTS=us_ofac,us_non_sdn,us_csl,us_tel,us_fincen_311,eu_csl

      # Templated lists (most common). Flat filenames or the origin paths
      # both work. See "Upstream-shaped paths" below.
      - OFAC_DOWNLOAD_TEMPLATE=http://cache:8080/%s
      - US_CSL_DOWNLOAD_TEMPLATE=http://cache:8080/%s
      - US_NON_SDN_DOWNLOAD_TEMPLATE=http://cache:8080/%s

      # Non-templated lists
      - EU_CSL_DOWNLOAD_URL=http://cache:8080/eu_csl.csv
      - FINCEN_311_DOWNLOAD_URL=http://cache:8080/fincen_311.html
      - US_TEL_URL=http://cache:8080/us_tel.json

      # Watchman defaults this to 60s. Cold fetches of the large CSVs can
      # take longer while nginx is still reading the origin (180s).
      - DOWNLOAD_TIMEOUT=180s
```

This is the same configuration as `docker-compose.yml`. Watchman's [environment variable reference](https://moov-io.github.io/watchman/config/) describes each variable. The [Caching Data Files](https://moov-io.github.io/watchman/cache-data-files/) page of the Watchman docs has more on `*_DOWNLOAD_TEMPLATE`, `*_DOWNLOAD_URL` and `INITIAL_DATA_DIRECTORY`.

### EU CSL origin outage (optional)

Watchman treats a failed download of a requested list as an error and does not start. When the EU origin is down on a cold cache, you can add `IGNORED_DOWNLOAD_ERRORS=eu_csl` to the Watchman environment. Watchman then starts **without EU CSL data**, so it does not screen against the EU list and it reports no EU matches. The compose file does not set it by default. Use it only while the EU origin is down, and remove it after the origin recovers. The EU origin returned HTTP 500 on 2026-11-23 and returned HTTP 200 again by 2026-12-02. If the cache already has a copy of `eu_csl.csv`, it serves that copy as stale and you do not need the setting.

### Supported Lists

| List            | Watchman Env Var(s)                     | nginx path on cache          | Notes                              |
|-----------------|-----------------------------------------|------------------------------|------------------------------------|
| US OFAC         | `OFAC_DOWNLOAD_TEMPLATE`                | `/sdn.csv`, `/add.csv`, ...  | 4 files, ~8.7 MB. 302 → S3 (followed internally) |
| US Non-SDN      | `US_NON_SDN_DOWNLOAD_TEMPLATE`          | `/CONS_PRIM.CSV`, ...        | 4 files, ~0.4 MB. 302 → S3 (followed internally) |
| US CSL          | `US_CSL_DOWNLOAD_TEMPLATE` / `_URL`     | `/consolidated.csv`          | ~17 MB, Azure, frequently flaky    |
| US TEL          | `US_TEL_URL`                            | `/us_tel.json`               | ~68 KB, OpenSanctions JSON. 302 (followed internally) |
| EU CSL          | `EU_CSL_DOWNLOAD_URL`                   | `/eu_csl.csv`                | ~25 MB                             |
| UK Sanctions    | `UK_SANCTIONS_LIST_URL`                 | `/UK_Sanctions_List.csv`     | Optional, ~51 MB                   |
| UN CSL          | `UN_CONSOLIDATED_LIST_URL`              | `/un_consolidated.xml`       | Optional, ~2.2 MB. XML — use the correct env var! 302 (followed internally) |
| FinCEN 311      | `FINCEN_311_DOWNLOAD_URL`               | `/fincen_311.html`           | ~35 KB HTML page                   |

Every file is cached for 48 hours. Sizes are from the origins on 2026-12-02 and change as the lists change. The default `INCLUDED_LISTS` need about 52 MB. The UK and UN lists add about 53 MB.

**Important**: US OFAC / Non-SDN / CSL are CSV only. Feeding the UN XML URL into any `US_CSL_*` variable will produce exactly the parse error the cache was built to avoid. US TEL is JSON (`us_tel.json`) via OpenSanctions and uses `US_TEL_URL` (requires watchman v0.64.0+).

### Upstream-shaped paths

Watchman's configuration docs keep the origin path and only change the host. Those URLs used to 404 here. They are rewritten onto the flat filenames above and share the same cache entry:

```text
OFAC_DOWNLOAD_TEMPLATE=http://cache:8080/api/PublicationPreview/exports/%s
US_NON_SDN_DOWNLOAD_TEMPLATE=http://cache:8080/api/PublicationPreview/exports/%s
US_CSL_DOWNLOAD_TEMPLATE=http://cache:8080/downloadable_consolidated_screening_list/v1/%s
EU_CSL_DOWNLOAD_URL=http://cache:8080/fsd/fsf/public/files/csvFullSanctionsList_1_1/content
UK_SANCTIONS_LIST_URL=http://cache:8080/docs/UK-Sanctions-List.csv
UN_CONSOLIDATED_LIST_URL=http://cache:8080/resources/xml/en/consolidated.xml
FINCEN_311_DOWNLOAD_URL=http://cache:8080/resources/statutes-and-regulations/special-measures/
US_TEL_URL=http://cache:8080/datasets/latest/us_state_terrorist_exclusion/targets.nested.json
```

FinCEN moved Special Measures to `/resources/statutes-and-regulations/special-measures/` in November 2026. The previous `/311-and-9714-special-measures` path is an HTTP 200 meta-refresh stub, which nginx does not follow. The cache fetches the new page and rewrites both origin-shaped paths onto `/fincen_311.html`.

Inside this compose file the cache answers as `cache` or `watchman-cache` on port 8080. From the host it is `localhost:3000`. The flat `http://cache:8080/%s` form is what `docker-compose.yml` sets. The host name in the request does not change the cache key, so `cache`, `watchman-cache` and `localhost` share the same entries. Unknown names still return 404.

## How the Cache Actually Works

1. Watchman starts and begins parallel downloads using the URLs you gave it.
2. nginx receives the request. For the 8 OFAC/Non-SDN files, `us_tel.json` and `un_consolidated.xml`, the origin returns a 302. nginx intercepts it (`error_page 301 302 ... = @follow_redirect`) and performs the second fetch itself.
3. The final body is stored under the original stable filename (`/sdn_comments.csv`, `/CONS_ALT.CSV`, etc.) with a 48 h TTL.
4. On every subsequent request (including watchman restarts) you get a `cache:HIT` as long as the named volume still exists.

The `@follow_redirect` location and the calling locations contain the large-buffer + long-timeout + retry hardening that makes cold-start success much more likely.

## Persistence Strategy (The Real Secret)

The named volume `cache-storage` mounted at `/var/cache/nginx` is the highest-leverage thing in this setup. Cached bodies live in `cache/` inside that mount, not at the volume root. An ext4 volume has a root-owned `lost+found` directory there, and nginx logs a permission error if it tries to scan it.

- A successful cold start populates the volume with complete copies.
- Every future `docker compose up` (without `-v`) is fast and almost entirely cache hits.
- In production, **do not** delete this volume on routine deploys or restarts.

To force a completely cold start (useful for testing):

```bash
make teardown
make up
```

## Outage Resilience & Stale Content Serving

This is the mechanism that protects watchman when government sources are completely unavailable for extended periods (the US CSL has had multi-day outages, for example).

### How it works

- Cached responses have a **freshness lifetime** of **48 hours** on every allow-listed file. Each list location and `@follow_redirect` set `proxy_cache_valid 200 48h` (OFAC, Non-SDN, US CSL, US TEL, EU CSL, UK, UN, and FinCEN 311). The global default of 24 hours is not used for those paths.
- After 48 hours, the cached copy is marked **stale**.
- When the origin is down or returns errors, the directive `proxy_cache_use_stale error timeout ... http_5xx updating` tells nginx to **serve the stale copy** to the client (watchman) instead of failing the request.
- `proxy_cache_background_update on` lets nginx attempt to refresh the content in the background while still serving the old good version to watchman.
- The cache zone setting `inactive=7d` means a file remains on disk (and therefore eligible to be served stale) as long as it has been accessed at least once in the last 7 days.
- `proxy_ignore_headers Cache-Control Expires ...` is set globally, so the origin cannot force a shorter cache lifetime.

### Real-world example

If the US CSL (`/consolidated.csv`) went down for 3 days:

- A successful copy fetched before the outage would be served normally for the first 48 hours.
- After 48 hours it would be served as **stale** for the remaining time.
- Watchman would continue to receive a complete, valid CSV and would not crash or restart.
- The only ways this protection would be lost are:
  - The named `cache-storage` volume was deleted (`make teardown`, or `docker compose down -v`).
  - The cached entry went completely untouched for more than 7 days.

48-hour freshness on every allow-listed file, stale serving, and 7-day disk retention are why this cache exists.

## Offline and restricted networks

The cache is a cache, not an offline mirror. It must reach each list origin at least once to fill the volume. A request for a file that is not in the cache fails when the origin is not reachable. After the volume has a copy, nginx serves it as stale when the origin cannot be reached, including when DNS fails. An entry that nobody requests for 7 days (`inactive=7d`) is removed.

### Network access

The cache connects to the origins over HTTPS (port 443). It does not use `HTTP_PROXY` or `HTTPS_PROXY`. Allow outbound traffic from the cache container to these hosts:

| Host | Used for |
|------|----------|
| `sanctionslistservice.ofac.treas.gov` | US OFAC and Non-SDN (302 to the S3 host below) |
| `wc2h-sls-prod-public-published.s3.us-gov-west-1.amazonaws.com` | US OFAC and Non-SDN files after the 302 |
| `data.trade.gov` | US CSL |
| `data.opensanctions.org` | US TEL |
| `webgate.ec.europa.eu` | EU CSL |
| `sanctionslist.fcdo.gov.uk` | UK Sanctions (optional) |
| `scsanctions.un.org` and `unsolprodfiles.blob.core.windows.net` | UN CSL (optional, 302 to the second host) |
| `www.fincen.gov` | FinCEN 311 |

The redirect targets can change. Check the `Location` header the origin returns if a firewall blocks a fetch.

### DNS resolver

nginx finds the origins at request time with the servers in `docker/nginx-cache/resolver.conf`. The default list is the public servers `8.8.8.8`, `8.8.4.4` and `1.1.1.1`. These servers fail on a network that only allows internal DNS. The cache then cannot fetch a file that is not cached.

To use your own DNS server, change `resolver.conf` and keep `ipv6=off`:

```nginx
resolver 10.0.0.2 valid=30s ipv6=off;
```

Mount the file over the one in the image:

- With Compose, uncomment the `resolver.conf` line under the `cache` volumes in `docker-compose.yml`. Then run `docker compose up -d cache`. A new mount applies only when Compose makes the container again. `docker compose restart cache` does not add the mount.
- With `docker run`, add `-v "$PWD/docker/nginx-cache/resolver.conf":/etc/nginx/resolver.conf:ro` and run the command from the root of this repository. Use an absolute path. Some Docker versions do not accept a relative path such as `./resolver.conf`, or read it as a volume name.

### Seed the cache from another machine

1. On a machine with internet access, run `make up` and wait for `make ping` to print `PONG`. This fills the cache for the lists in `INCLUDED_LISTS`.
2. Back up the cache volume. `docker volume ls` shows its name. It is `<project>_cache-storage`, for example `watchman-cache_cache-storage`. The container writes the archive to its output, and the host shell writes it to a file. Thus the file is owned by your user and is not in the repository checkout:

   ```bash
   mkdir -p "$HOME/watchman-cache-backup"
   docker run --rm -v watchman-cache_cache-storage:/data alpine \
     tar czf - -C /data . > "$HOME/watchman-cache-backup/cache-storage.tgz"
   ```

3. Copy `cache-storage.tgz` to the restricted network and restore it into an empty volume. The labels let Compose use the volume as the `cache-storage` volume of the `watchman-cache` project:

   ```bash
   docker volume create \
     --label com.docker.compose.project=watchman-cache \
     --label com.docker.compose.volume=cache-storage \
     watchman-cache_cache-storage
   docker run --rm -i -v watchman-cache_cache-storage:/data alpine \
     tar xzf - -C /data < "$HOME/watchman-cache-backup/cache-storage.tgz"
   ```

   If you use a different Compose project name (`-p` or `COMPOSE_PROJECT_NAME`), replace `watchman-cache` in the volume name and in the project label.

4. Start the stack with `make up`. The cache serves the restored files while they are fresh (48 hours), and as stale copies after that when it cannot reach the origins.

Use the same backup steps to keep a copy of a good cache before an upgrade. Stop writes first with `docker compose stop cache` if you need a consistent copy. The restore must keep file ownership, so `tar` runs as root in the container as shown. The image sets the owner of `cache/` and `temp/` again on start.

### Watchman `INITIAL_DATA_DIRECTORY`

Watchman can read the list files from a local folder at startup instead of downloading them. Set `INITIAL_DATA_DIRECTORY` to the folder and use the same flat file names as the cache (`sdn.csv`, `consolidated.csv`, `eu_csl.csv` and the others in [Supported Lists](#supported-lists)). Watchman replaces these files with downloaded copies on its next refresh, so keep `*_DOWNLOAD_TEMPLATE` and `*_DOWNLOAD_URL` pointed at the cache. The cache serves the refresh. Watchman's [Caching Data Files](https://moov-io.github.io/watchman/cache-data-files/) page has the list of file names.

## Customization

### Cache TTLs

Edit `docker/nginx-cache/nginx.conf`:

```nginx
# Global default. Every list location and @follow_redirect override this to 48h.
proxy_cache_valid 200 24h;

location = /consolidated.csv { ... proxy_cache_valid 200 48h; ... }
location = /us_tel.json { ... proxy_cache_valid 200 48h; ... }
location = /fincen_311.html { ... proxy_cache_valid 200 48h; ... }
location @follow_redirect { ... proxy_cache_valid 200 48h; ... }
```

The cache zone itself uses `inactive=7d`.

See the **Outage Resilience & Stale Content Serving** section above for why the 48 h lifetime on every list plus 7-day inactive retention matters when an origin is down for multiple days.

### Adding a New List

1. Add an exact `location = /your-file.csv { ... }` block in `nginx.conf`.
2. Set the corresponding watchman env var to point at `http://cache:8080/your-file.csv`.
3. (Optional) Mount your own `nginx.conf` for CI or advanced use.

Unknown paths return 404 — the cache is deliberately not an open proxy.

### Other Common Changes

- Change the DNS resolver (see [Offline and restricted networks](#offline-and-restricted-networks))
- Adjust buffer sizes or timeouts for your network
- Add `proxy_ssl_verify on` + CA bundle if you need stricter TLS

After editing the bind-mounted config, run:

```bash
docker compose restart cache
```

## Testing

A pure-Go integration test (no external dependencies) exists. GitHub Actions runs it on every branch push and pull request.

```bash
make test          # full cold-start + log validation (can take up to 15 min). Needs Docker
make test-short    # skips the integration test
```

`make test` fails when `docker` is not in `PATH`. To skip the integration test on purpose, for example on a machine without Docker, run `WATCHMAN_CACHE_SKIP_DOCKER=1 make test`. The test is then skipped and does not prove a cold start.

It brings the stack up, waits for health, asserts that watchman reports PONG, and greps logs for both positive ("finished X download") and negative failure strings.

The integration test is isolated from the stack that `make up` starts. It reads `docker-compose.yml` and writes a test copy to a temporary directory. Each `docker compose` command of the test uses explicit `--project-name`, `--file` and `--project-directory` options. The test copy has these differences:

- The Compose project is `watchman-cache-integration-test`, so the containers, the network and the cache volume have different names.
- The containers have no fixed `container_name`.
- Docker selects free host ports on `127.0.0.1`. Ports `3000`, `8084` and `9094` are not used, so the test can run while the default stack runs.
- The cache image is `watchman-cache:integration-test`, not `watchman-cache:local`.

The test removes only its own containers, network, volume and image tag. It does not stop or delete the `watchman-cache` project or the `watchman-cache_cache-storage` volume. Every test run is a cold start. A `docker-compose.override.yml` file does not apply to the test.

## Makefile Targets

| Target         | Description                              |
|----------------|------------------------------------------|
| `make help`    | List the targets                         |
| `make pull`    | Pull the pinned watchman image           |
| `make up`      | Build cache + start both services        |
| `make down`    | Stop containers and keep the cache volume |
| `make restart` | Restart the stack                        |
| `make teardown`| Remove containers, cache volume, and local image |
| `make logs`    | Tail both services                       |
| `make logs-cache` / `logs-watchman` | Tail just one side                |
| `make ping`    | Quick health check against watchman (prints `PONG`) |
| `make cache-health` | Hit the cache `/health` endpoint    |
| `make cache-status` | Show the last 30 lines of the cache log, from `docker compose logs` (HIT and MISS) |
| `make test`    | Run the integration test (needs Docker)  |
| `make test-short` | Run the unit tests and skip the integration test |
| `make clean`   | Same as `make teardown`                  |

## Troubleshooting

**First start is slow** — expected on a cold volume. With the default `INCLUDED_LISTS`, 12 files are fetched from the internet on a true cold start (4 OFAC + 4 Non-SDN + CSL + US TEL + EU CSL + FinCEN 311). Subsequent starts should be seconds.

**Still seeing "unexpected EOF" or "max retries" on cold start?**
- This is almost always a transient origin failure during the initial parallel burst.
- Watchman's download client times out at `DOWNLOAD_TIMEOUT`, which defaults to **60s**. nginx will keep reading a cold origin for up to **180s**. If Watchman gives up first, raise `DOWNLOAD_TIMEOUT` (this stack sets `180s`) so the client waits for the cache to finish the fetch.
- The cache + named volume makes the *second* and later starts reliable.
- Capture `make logs-cache` and `make logs-watchman` around the failure window.

**IPv6 "Network unreachable" errors**
- The resolver is intentionally configured with `ipv6=off`. Some government hostnames still log AAAA attempts; the connection falls back to IPv4.

**XML inside a US CSL error**
- You set `US_CSL_DOWNLOAD_URL` (or the template) to the UN consolidated XML URL. US lists are CSV only. See the warning block in `docker-compose.yml`.

**Cache never hits**
- `make teardown` or `docker compose down -v` ran between starts. `make down` stops containers and keeps the volume.
- The bind mount for `nginx.conf` is missing or wrong.

## Production Notes

- Pull a published tag (`moov/watchman-cache:v1.1.1`) or mount the nginx config read-only from your own repository.
- Set `DOWNLOAD_TIMEOUT=180s` on Watchman. The default of 60s is shorter than this cache's cold-origin read timeout.
- Keep the `cache-storage` volume for the lifetime of the deployment. Stop with `make down`. `make teardown` deletes the volume.
- Consider increasing `max_size` on the cache zone if you run many lists or very long TTLs.
- The healthcheck on the cache (`/health`) is intentionally trivial and fast.
- Watch the access log for `cache:MISS` rates after the initial population window.

## Image tags

Release notes for every tag are on the [GitHub releases page](https://github.com/moov-io/watchman-cache/releases).

| Tag | Date | Change |
|-----|------|--------|
| `v1.1.1` | 2026-12-10 | Updates Go dependencies. |
| `v1.1.0` | 2026-12-02 | Uses the 48-hour cache time for files that the origin redirects. The cache key does not include the host. Watchman does not start when the EU CSL download fails, unless you set `IGNORED_DOWNLOAD_ERRORS=eu_csl`. See [EU CSL origin outage](#eu-csl-origin-outage-optional). |
| `v1.0.3` | 2026-11-16 | Fetches FinCEN Special Measures from the new origin page. See [Upgrading from v1.0.2](#upgrading-from-v102-fincen-311-page). |
| `v1.0.2` | 2026-10-26 | Updates Alpine `brotli-libs` to 1.2.1. |
| `v1.0.1` | 2026-09-22 | Stores cached files in `/var/cache/nginx/cache` so nginx does not scan `lost+found` on the volume. |
| `v1.0.0` | 2026-09-22 | First release. |

## License

MIT. See [LICENSE](LICENSE).

## Contributing

Improvements to the nginx configuration, additional list mappings, better test coverage, or documentation are very welcome. Open an issue or PR.
