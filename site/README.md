# rockband.idiosynchronic.com status page

One static page that shows whether band3's two servers on the VM are up, GoCentral's
numbers and most popular songs, the latest scores, each song's leaderboards and the server's
Battles. Caddy serves it and passes a few read-only JSON calls, band3's bug reports
and party pages through to the servers on the same machine:

| Path | Goes to | |
|---|---|---|
| `/api/stats` | GoCentral's `GET /stats` on `127.0.0.1:8080` | scores, machines, setlists, characters, bands, active gatherings, top 3 songs |
| `/api/song_list` | GoCentral's `GET /song_list` | the song IDs with scores |
| `/api/leaderboard/<song>/<part>` | GoCentral's `GET /leaderboards/song` | a song's top 10 for one part (GoCentral's role ID, 0 to 10) |
| `/api/battles` | GoCentral's `GET /battles` | the server's own Battles; players' Battles aren't in it |
| `/api/battle/<id>` | GoCentral's `GET /leaderboards/battle` | a Battle's top 10 |
| `/api/recent` | the file `/var/lib/band3-latest-scores/recent.json` | the latest scores ([below](#latest-scores)) |
| `/api/rooms` | band3-rooms' `GET /stats` on `127.0.0.1:19533` (`ROOMS_STATS`) | players online, open rooms (the page doesn't show the version) |
| `/api/songs?ids=` | band3-rooms' `GET /songs` on the same address (`ROOMS_SONG_NAMES`) | names band3 players sent for song IDs (band3-rooms' README, Song names) |
| `POST /api/reports` | band3-reports' `POST /reports` on `127.0.0.1:19534` (`REPORTS_LISTEN`) | bug reports from band3, at most 2 MB (band3-rooms' README, Bug reports); its `/stats` isn't reachable |
| `/p/*` | band3-party on `127.0.0.1:19536` (`PARTY_LISTEN`) | a band3 party's guest page and what it asks for (band3-rooms' README, Party page); its `/stats` isn't reachable |

Nothing else of GoCentral's REST API (which has admin endpoints) is reachable: any other
`/api/` path is a 404, anything else but GET under `/api/` is a 405, and the upstreams only ever
see these GETs, with nothing from the visitor but the digits in the path (or, for band3-rooms'
`GET /songs`, `ids`), and no cookies or `Authorization`.

| File | |
|---|---|
| `index.html` | the page: inline CSS and JS, no build step. Polls every 30 s; a failed call shows that part unavailable and leaves the rest. `/#song-<id>` opens a song's leaderboards. The Battles section shows once the server has one |
| `fonts/` | Montserrat, cut down to Latin letters (SIL Open Font License, `LICENSE.txt`); the font band3's launcher uses. The look follows Rock Band 3's menus with the launcher's colours, all in CSS and SVG: nothing here comes from the game |
| `songs.json` | song names for GoCentral's numeric IDs; an ID not in it is asked of `/api/songs`, and one neither knows shows as "Song #ID" |
| `Caddyfile` | `/etc/caddy/Caddyfile` on the VM |
| `latest-scores/` | the job behind `/api/recent`, and its systemd service and timer |
| `deploy.ps1` | copies the page (and the Caddyfile and the job) to the VM and reloads Caddy |
| `tools/make_songs_json.py` | makes `songs.json` |

## Running it locally

Caddy (a single binary from https://github.com/caddyserver/caddy/releases), the production
Caddyfile with its placeholders pointed at local servers, and anything answering `/stats`
for GoCentral (a real GoCentral, or a small mock):

```powershell
# band3-rooms with its stats endpoint on
$env:ROOMS_REQUIRE_PROOF = "false"; $env:ROOMS_LISTEN = "127.0.0.1:18532"; $env:ROOMS_STATS = "127.0.0.1:18089"
go run ./cmd/band3-rooms

# in another window: Caddy on plain HTTP, port 18080
$env:SITE_ADDRESS = "http://127.0.0.1:18080"
$env:SITE_ROOT = "$PWD\site"
$env:GOCENTRAL_UPSTREAM = "127.0.0.1:18088"   # GoCentral's REST port, or a mock
$env:ROOMS_UPSTREAM = "127.0.0.1:18089"
$env:PARTY_UPSTREAM = "127.0.0.1:19536"       # band3-party, for party pages
$env:SCORES_ROOT = "path\to\a\folder"          # with a recent.json, for the latest scores
$env:CADDY_ADMIN = "localhost:18019"
caddy run --config site\Caddyfile --adapter caddyfile
```

Then open http://127.0.0.1:18080/. `caddy validate --config site\Caddyfile --adapter caddyfile`
checks the file as production has it.

## Latest scores

GoCentral keeps only each player's best score per song and part, and not when it was last
beaten. `latest-scores/latest_scores.py` runs every 2 minutes (`band3-latest-scores.timer`),
reads the scores and player names from GoCentral's database with `mongoexport`, compares them
with last time and writes the newest 8 plays to `recent.json`. So a play that doesn't beat the
player's own best isn't listed, and the time is when the score reached the server: the game sends
scores it couldn't upload at a later login. A score deleted from the database leaves the list
by itself.

It runs as `gocentral`, the only user that can read `/opt/gocentral/.env`, and never writes to
the database. `journalctl -u band3-latest-scores` has any failure; the list then stays as it was.
Tests: `cd site/latest-scores && python -m unittest test_latest_scores`.

## songs.json

The disc's 83 songs come from `songs/gen/songs.dtb` in the game's archive, read through
band3_recomp's `tools/read_game_config.py`:

```sh
python site/tools/make_songs_json.py --band3-recomp ../band3_recomp
```

Official DLC isn't in that archive. To add it, pass each package's `songs/songs.dta` (text
DTA, extracted from the package), after the disc's; later files win for the same ID:

```sh
python site/tools/make_songs_json.py --band3-recomp ../band3_recomp dlc/*/songs.dta
```

DLC, RBN songs and customs can also come from band3's own song lists: each profile's
`band3_game_songs.json` lists every song band3 loaded, customs' IDs included. Pass any
number with `--band3-songs`; the DTA sources win over them for the same ID:

```sh
python site/tools/make_songs_json.py --band3-recomp ../band3_recomp --band3-songs path/to/band3_game_songs.json
```

Entries need their own `name`, `artist` and numeric `song_id`; fakes (lessons, test songs),
anything under `#ifndef _SHIP` and customs' text IDs are left out. Tests:
`cd site/tools && python -m unittest test_make_songs_json`.

## Deploying

Once, on the VM (not done yet):

1. Install Caddy from its Debian repository (https://caddyserver.com/docs/install#debian-ubuntu-raspbian).
2. Open the web ports: a firewall rule `allow-web`, tcp:80,443, target tag `band3-rooms`.
   Caddy gets its certificate for `rockband.idiosynchronic.com` by itself once 80 and 443 reach it.
3. Turn on band3-rooms' stats endpoint: add `ROOMS_STATS=127.0.0.1:19533` to
   `/etc/band3-rooms.env`, with a band3-rooms build that has it, then
   `sudo systemctl restart band3-rooms`.
4. For the names band3 players send (customs and DLC songs.json doesn't have): add
   `ROOMS_SONG_NAMES=/var/lib/band3-rooms/song-names.json` (and, if wanted,
   `ROOMS_SONG_NAMES_BLOCKLIST=` a word list) to `/etc/band3-rooms.env`, with a band3-rooms
   build that has it and the unit's `StateDirectory=band3-rooms`, then restart it.

Then, from Windows, at the repo root:

```powershell
.\site\deploy.ps1            # page, songs.json, Caddyfile and latest-scores; validates, then reloads Caddy
.\site\deploy.ps1 -PageOnly  # page and songs.json only
```
