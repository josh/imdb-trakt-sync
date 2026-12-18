# imdb-trakt-sync

Sync IMDb watchlist and ratings to Trakt

Reads IMDb watchlist and ratings CSV exports and updates Trakt to match. IMDb is the source of truth, and nothing is ever written back to it.

## Usage

```sh
go install github.com/josh/imdb-trakt-sync@latest
export TRAKT_CLIENT_ID=...
export TRAKT_ACCESS_TOKEN=...
export IMDB_WATCHLIST_URL=https://example.com/watchlist.csv
export IMDB_RATINGS_URL=https://example.com/ratings.csv
imdb-trakt-sync --dry-run
```

This runs every sync below in order. If one fails, the rest still run and the exit status is non-zero. Name a command to run just that one, such as `imdb-trakt-sync sync-ratings --dry-run`.

| Command | Description |
| --- | --- |
| `sync-watchlist` | Add and remove movies and shows so the Trakt watchlist matches IMDb. |
| `sync-ratings` | Copy IMDb ratings that are missing or different on Trakt. Titles rated only on Trakt are left alone. |
| `sync-history` | Mark movies rated on IMDb as watched on their rating date, unless Trakt already has a play. |

Run it on a schedule, such as the hourly [Sync workflow](.github/workflows/sync.yml).

## Configuration

Flags go before or after any command and take precedence over the environment.

| Environment variable | Flag | Description |
| --- | --- | --- |
| `TRAKT_CLIENT_ID` | `-trakt-client-id` | Trakt OAuth client ID. |
| `TRAKT_ACCESS_TOKEN` | `-trakt-access-token` | Trakt API access token. Trakt access tokens expire, so keep it refreshed. |
| `TRAKT_API_URL` | `-trakt-api-url` | Trakt API base URL. Defaults to `https://api.trakt.tv`. |
| `IMDB_WATCHLIST_URL` | `-imdb-watchlist-url` | IMDb watchlist CSV URL or local path. Required by `sync-watchlist`. |
| `IMDB_RATINGS_URL` | `-imdb-ratings-url` | IMDb ratings CSV URL or local path. Required by `sync-ratings` and `sync-history`. |
| `DRY_RUN` | `-dry-run`, `-n` | Show what would change without changing anything. |
| `VERBOSE` | `-verbose`, `-v` | Enable verbose logging. |
| | `-version`, `-V` | Print the version. |

`TRAKT_API_URL` can point at an authenticating proxy that adds `trakt-api-key: <client id>` and `Authorization: Bearer <access token>` to each request. `TRAKT_CLIENT_ID` and `TRAKT_ACCESS_TOKEN` are then optional, and any that are set are still sent.
