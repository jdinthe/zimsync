# zimsync

Keeps a folder of [Kiwix](https://kiwix.org) ZIM archives up to date with a list, and keeps
kiwix-serve's library in step so new archives appear without a restart.

- **Checks** download.kiwix.org on a schedule and reports, per archive, whether a newer release
  exists.
- **Downloads** a newer release only once the local copy is older than its `max-age` (so a big
  archive needn't be fetched every month), or when asked. Smallest first; resumable; verified
  against the published SHA-256; refuses to start if it would leave less than a reserve free.
  The old release is deleted once the new one is complete.
- **Writes the library** for kiwix-serve with `kiwix-manage` (bundled in the image, so the
  format matches the Kiwix version). Run kiwix-serve with `--library … --monitorLibrary`.
- **Reports** over HTTP: a status page, and JSON for Home Assistant.

## The list

One archive per line, `<directory> <name> [max-age=<age>]`, from
<https://download.kiwix.org/zim/>. `#` starts a comment. A name ending in `*` takes every
matching archive in that directory. The list is re-read on every check.

```
wikipedia       wikipedia_en_all_maxi   max-age=180d   # 119 GB: twice a year is plenty
wiktionary      wiktionary_en_all_nopic
devdocs         devdocs_en_*                           # every DevDocs docset
stack_exchange  cooking.stackexchange.com_en_all  max-age=never   # report only
```

`max-age` is measured from the release month in the file name (`_2026-10`): `90d`, `12h`, `0`
(take every release) or `never` (report newer releases, but download only when asked). Archives
missing from the disk are downloaded whatever their max-age. ZIM files on disk that no line
covers are reported as "not in the list" and left alone.

## Archive states

| state         | meaning                                                              |
|---------------|----------------------------------------------------------------------|
| `current`     | the newest release is on disk                                         |
| `outdated`    | a newer release exists; the local copy isn't max-age old yet          |
| `due`         | a newer release exists and the local copy is max-age old: downloads next run |
| `missing`     | nothing on disk: downloads next run                                   |
| `downloading` | in progress                                                           |
| `unavailable` | the server has no release with this name (renamed? typo?)             |
| `unknown`     | the server's listing couldn't be read on the last check               |

A failed download keeps its state and gets an `error` (cleared by the next success).

## Running

```yaml
services:
  zimsync:
    image: ghcr.io/jdinthe/zimsync:0.1
    restart: unless-stopped
    ports: ["8091:8080"]
    environment:
      ZIMSYNC_MAX_AGE: 90d
    volumes:
      - ./config:/config      # zims.txt; state.json is written here
      - /srv/kiwix:/data      # the ZIM files; library.xml is written here
  kiwix:
    image: ghcr.io/kiwix/kiwix-serve:3.8.2   # same version as the kiwix-tools zimsync is built on
    restart: unless-stopped
    command: ["--library", "/data/library.xml", "--monitorLibrary"]
    ports: ["8090:8080"]
    volumes:
      - /srv/kiwix:/data:ro
    depends_on: [zimsync]
```

zimsync writes `library.xml` when it starts; kiwix-serve won't start without one.

Commands: `zimsync serve` (the default), `zimsync check` (check once and print, downloads
nothing), `zimsync sync` (check and download what's due, then exit), `zimsync health`.

### Settings

| variable               | default                         |                                                       |
|------------------------|---------------------------------|-------------------------------------------------------|
| `ZIMSYNC_LIST`         | `/config/zims.txt`              | the list                                              |
| `ZIMSYNC_DIR`          | `/data`                         | ZIM folder                                            |
| `ZIMSYNC_STATE`        | `/config/state.json`            | `""` keeps state in memory                            |
| `ZIMSYNC_LISTEN`       | `:8080`                         |                                                       |
| `ZIMSYNC_CHECK_EVERY`  | `24h`                           | how often to look for new releases                    |
| `ZIMSYNC_MAX_AGE`      | `90d`                           | default max-age for lines without one                 |
| `ZIMSYNC_ACQUIRE`      | `auto`                          | `manual`: only download when asked                    |
| `ZIMSYNC_RESERVE`      | `20GB`                          | free space a download must leave                      |
| `ZIMSYNC_LIBRARY`      | `library.xml`                   | in `ZIMSYNC_DIR`; `""` to not write one               |
| `ZIMSYNC_KIWIX_MANAGE` | `kiwix-manage`                  |                                                       |
| `ZIMSYNC_BASE_URL`     | `https://download.kiwix.org/zim`|                                                       |
| `ZIMSYNC_LOG`          | `info`                          | `debug`, `info`, `warn`, `error`                      |

## HTTP

| request                    |                                                                     |
|----------------------------|---------------------------------------------------------------------|
| `GET /`                    | status page                                                         |
| `GET /status`              | JSON: `summary` counts, `archives`, `download` progress, `disk`, `library`, `unmanaged` |
| `GET /healthz`             | `ok`                                                                |
| `POST /check`              | check now (and download, with `ZIMSYNC_ACQUIRE=auto`)               |
| `POST /acquire`            | check, then download what's due or missing                          |
| `POST /acquire?name=<n>`   | check, then download these archives' newest release whatever their max-age (repeatable) |

Triggers answer `202`, or `409` if a check or download is already running. There's no
authentication: keep the port on a trusted network.

### Home Assistant

```yaml
rest:
  - resource: http://nas.local:8091/status
    scan_interval: 900
    sensor:
      - name: Kiwix updates
        value_template: "{{ value_json.summary.updates }}"
        json_attributes_path: "$.summary"
        json_attributes: [current, outdated, due, missing, unavailable, failed]
      - name: Kiwix problems
        value_template: "{{ value_json.summary.failed + value_json.summary.unavailable }}"
```

## Development

```sh
go test -race ./...
ZIMSYNC_LIST=./zims.txt ZIMSYNC_DIR=/tmp/zims ZIMSYNC_STATE= ZIMSYNC_LIBRARY= go run . check
```

Images are built by GitHub Actions: `main` → `:edge`, tag `v1.2.3` → `:1.2.3` and `:1.2`.
