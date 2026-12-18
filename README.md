# notebook2trakt

Turn photos of handwritten movie lists (notebook pages) into "watched" entries on
[Trakt](https://trakt.tv), with an unknown watch date.

Gemini (free tier) reads the handwriting, including shorthand like "Harry Potter 3".
Each line is matched against Trakt, and movies already in your history are skipped.
Anything uncertain is kept in a local list for you to check by hand.

## How it works

```mermaid
flowchart LR
    A[Folder: 1.jpg, 2.jpg, …] -->|page order| B[Fix rotation, resize,<br/>strip EXIF/GPS]
    B --> C[Gemini: read lines<br/>→ title + year JSON]
    C --> D[Match on Trakt<br/>title · year · aliases]
    D -->|confident| E[Ready to add]
    D -->|uncertain / not found| F[Problems list]
    D -->|in your history / duplicate| G[Skipped]
    E -->|you confirm once| H[Trakt history<br/>watched_at: unknown]
```

- Pages are processed **in order**. Each page gets the end of the previous one as context,
  so a series can continue across a page break.
- A line counts as **matched** only when one Trakt movie has the same (normalized) title,
  the year matches within ±1, and Gemini was confident. Regional titles are checked too,
  e.g. "Sorcerer's Stone" vs "Philosopher's Stone".
- Everything else (unclear handwriting, ambiguous titles, no result) goes to the
  **problems** list, stored in a local SQLite database.
- Just before adding, your Trakt history is fetched again. A movie that is already
  there never gets a second play.

## Setup

1. Install Go (version in `go.mod`).
2. `cp .env.example .env` and fill in:
   - `TRAKT_CLIENT_ID`: create an API app on Trakt and add
     `http://localhost:8080/auth/callback` as its Redirect URI. PKCE apps have no client secret.
   - `GEMINI_API_KEY`: from <https://aistudio.google.com/apikey>.
3. Connect your Trakt account: `go run ./cmd/n2t auth`.
   The token is stored in `data/trakt_token.json` (gitignored, mode 0600).

## Usage

Put the page photos in one folder, named by page number: `1.jpg`, `2.jpg`, `3.jpg`, …

```bash
go run ./cmd/n2t batch -dry-run ~/Downloads/notebook   # read + match everything, add nothing
go run ./cmd/n2t batch ~/Downloads/notebook            # same, then asks once before adding
go run ./cmd/n2t problems                              # lines that need your attention
```

`batch` prints every line of every page as it goes (✅ will be added, ⏭ already watched or
duplicate, ⚠️ problem). It then lists all movies to add, asks once, and prints each movie
it actually added.

Every run reads all pages again, except pages already added to Trakt. If a run is
interrupted (for example, Gemini stays busy), continue with `-resume`, which skips the
pages already read.

Fixing a problem line:

```bash
go run ./cmd/n2t search "harry potter prisoner"     # find the Trakt ID
go run ./cmd/n2t add --trakt 547 -item 42           # add it and mark problem 42 as solved
go run ./cmd/n2t problems -skip 42                  # or: don't add it, just clear it
```

Other commands: `n2t extract page.jpg` (Gemini output for one photo), `n2t process page.jpg`
(read and match one page), `n2t pages` (stored pages).

## Coming back later

- **Trakt login expired?** The token lasts 7 days and refreshes automatically while you use
  the tool. After a long break, run `go run ./cmd/n2t auth` again.
- **Gemini model retired?** Model names change often. List the current ones with
  `curl -H "x-goog-api-key: $GEMINI_API_KEY" https://generativelanguage.googleapis.com/v1beta/models`
  and set a Flash/Flash-Lite model that takes images in `.env` as `GEMINI_MODEL=…`.
  Check it on one page first: `go run ./cmd/n2t extract 1.jpg`.
- **"Gemini is busy (503)"** is normal on the free tier. The tool retries, and if it still
  stops, re-run with `-resume`.
- **Starting a new notebook?** Pages are keyed by number, so use a fresh data folder:
  `DATA_DIR=./data-notebook2 go run ./cmd/n2t …`. Copy `data/trakt_token.json` into that
  folder first, or run `auth` again.

## Development

```bash
make test    # go test -race ./...
make lint    # go vet + golangci-lint
make build   # bin/n2t (pure Go, CGO_ENABLED=0)
make hooks   # gitleaks pre-commit hook (brew install gitleaks)
```

Secrets live only in `.env`. Page photos, the database and the token stay in `data/`,
and private sample photos go in `testdata/private/`. All of these are gitignored, and
CI runs gitleaks on every push.

## Privacy

Page photos are sent to Google's Gemini API, after rotation, resizing and removal of
EXIF/GPS metadata. On the free tier Google may use requests to improve its products.
That's fine for handwritten movie titles, but don't photograph anything else on the page.
