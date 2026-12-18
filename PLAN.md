# notebook2trakt — Design notes

> Turn handwritten movie lists (photos of notebook pages) into "watched" entries on Trakt.

---

## 1. Goal & scope

- Input: photos of handwritten notebook pages, one per page, each with numbered lines like `4) Harry Potter 1`.
- Output: every movie added to the Trakt history with an **unknown watch date**.
- **Movies only** (no TV shows).
- Movies **already watched** on Trakt are **skipped**, so no extra play is added.
- Shorthand is resolved: `Harry Potter 3` → *Harry Potter and the Prisoner of Azkaban (2004)*.
- Anything unreadable, ambiguous or not found goes to a **problems** list, with page number and line number.
- Free to run: Gemini free tier and the free Trakt API.
- Runs locally as a CLI over a folder of page photos.

---

## 2. External APIs

### Trakt

Adding a movie with an unknown date:
```
POST https://api.trakt.tv/sync/history
{"movies":[{"ids":{"trakt":545},"watched_at":"unknown"}]}
```
Response:
```json
{"added":{"movies":1,"episodes":0},"updated":{"movies":0,"episodes":0},
 "not_found":{"movies":[],"shows":[],"seasons":[],"episodes":[],"people":[],"users":[]}}
```

Headers on every request:
```
Content-Type: application/json
trakt-api-version: 2
trakt-api-key: <TRAKT_CLIENT_ID>
Authorization: Bearer <access_token>     (user endpoints)
User-Agent: notebook2trakt/<version>
```

| Purpose | Endpoint |
|---|---|
| Login (PKCE) | `GET https://auth.trakt.tv/oauth/authorize?response_type=code&client_id=…&redirect_uri=…&state=…&code_challenge=…&code_challenge_method=S256` |
| Token exchange | `POST https://auth.trakt.tv/oauth/token` `{code, client_id, redirect_uri, grant_type:"authorization_code", code_verifier}` (no client secret) |
| Refresh | `POST https://auth.trakt.tv/oauth/token` `{refresh_token, client_id, redirect_uri, grant_type:"refresh_token"}` |
| Device login (apps with a secret) | `POST https://auth.trakt.tv/oauth/device/code`, then poll `/oauth/device/token` (400 pending, 429 slow down) |
| Search | `GET /search/movie?query=<q>&extended=full&limit=<n>` |
| Aliases | `GET /movies/{id}/aliases` (regional titles) |
| Watched movies | `GET /sync/watched/movies?page=N&limit=250`, following `X-Pagination-Page-Count` |
| Add to history | `POST /sync/history` (above) |
| Current user | `GET /users/settings` |

Notes:
- New Trakt API apps are PKCE-only and have no client secret. Every OAuth route is on `https://auth.trakt.tv`;
  all other calls go to `https://api.trakt.tv`.
- Access tokens last 7 days. Refresh tokens are **single-use**, so the new pair is saved immediately.
  Tokens are refreshed when less than a day is left, and once after a 401.
- The search endpoint ignores the `years` filter, so results are ranked locally.
- Rate limits: at most one authenticated POST per second; retry on 429 honoring `Retry-After`; GETs retry on 5xx.

### Gemini

- Key from Google AI Studio. Plain REST (`generateContent`); the key goes in the `x-goog-api-key` header, never in the URL.
- Structured output: `responseMimeType: "application/json"` plus a `responseSchema`.
- The model is configurable (`GEMINI_MODEL`) because model names change often. Measured on a 14-line test page:
  `gemini-3.5-flash-lite` was right on all 14 lines in 4–12 s and is the default; `gemini-3.8-flash` was just as
  accurate but took ~1 min.
- The free tier often answers 503 ("high demand"). These are retried after 5 s, 10 s and 20 s. On 429 the client
  waits for the `RetryInfo` delay.
- Free-tier requests may be used by Google to improve its products, which is fine for movie titles (see README).

---

## 3. Secrets & config

- Everything comes from environment variables, loaded from a local `.env` file (small built-in loader).
  `.env.example` is committed with empty values; `.env` never is.
- `DATA_DIR` (default `./data`, gitignored) holds the OAuth token (`trakt_token.json`), the SQLite DB (`n2t.db`),
  the stored page photos and `problems.csv`. All of these files are mode 0600.
- Private sample photos go in `testdata/private/`, which is gitignored.
- CI runs gitleaks over the full history on every push and pull request. `make hooks` installs a local
  pre-commit hook that runs gitleaks on staged changes.
- Secrets and tokens are never logged; the `Token` type redacts itself when printed.

---

## 4. Tech stack

- Go, standard library first. CLI with `flag` subcommands.
- SQLite via `modernc.org/sqlite` (pure Go, no CGO, so it cross-compiles anywhere).
- `github.com/disintegration/imaging`: EXIF orientation and resizing. Photos are re-encoded as JPEG with the long edge
  at most 2000 px, which also strips EXIF/GPS metadata before upload.

---

## 5. Repository layout

```
notebook2trakt/
├── cmd/n2t/                   # CLI: auth, search, add, extract, process, pages, batch, problems
├── internal/
│   ├── config/                # env loading + validation
│   ├── trakt/                 # API client, OAuth (PKCE + device), token storage/refresh
│   ├── gemini/                # page extraction (prompt, schema, retries)
│   ├── imageutil/             # orientation fix, resize, EXIF stripping
│   ├── matcher/               # extracted line → Trakt match decision
│   ├── store/                 # SQLite schema, migrations, queries
│   └── app/                   # pipeline: save page → extract → match → store; sync; folder scan
├── scripts/pre-commit         # gitleaks hook
├── .github/workflows/ci.yml
├── .env.example
├── Makefile
├── README.md
└── PLAN.md                    # this file
```

---

## 6. Data model (SQLite)

```sql
CREATE TABLE pages (
  id          INTEGER PRIMARY KEY,
  page_no     INTEGER NOT NULL,          -- notebook page number (from the file name)
  image_path  TEXT NOT NULL,
  status      TEXT NOT NULL,             -- uploaded | extracted | synced | error
  error       TEXT,
  created_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE items (
  id              INTEGER PRIMARY KEY,
  page_id         INTEGER NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
  line_no         INTEGER,               -- number as written in the notebook
  raw_text        TEXT NOT NULL,         -- exactly as read
  guess_title     TEXT,
  guess_year      INTEGER,
  confidence      TEXT,                  -- high | medium | low
  is_documentary  INTEGER DEFAULT 0,
  status          TEXT NOT NULL,         -- matched | needs_review | unresolved | already_watched | approved | added | failed | skipped
  trakt_id        INTEGER,
  trakt_title     TEXT,
  trakt_year      INTEGER,
  candidates_json TEXT,                  -- up to 5 Trakt candidates
  note            TEXT,
  updated_at      TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT);          -- e.g. watched-cache timestamp
CREATE TABLE watched (trakt_id INTEGER PRIMARY KEY);   -- cached watched set (refreshed every 10 min)
```

Migrations are versioned with `PRAGMA user_version`.

---

## 7. Extraction (Gemini)

One request per page: image + prompt + JSON schema. The prompt includes the last 5 lines of the previous page
(e.g. `13) Sherlock Holmes 2 → Sherlock Holmes: A Game of Shadows (2011)`), because a series can continue across a page break.

Prompt rules (see `internal/gemini`):
- For each line return `line_no`, `raw_text`, `title` (official English title as on TMDB/Trakt), `year`,
  `is_documentary`, `confidence` (high | medium | low), and up to 3 `alternatives`.
- "X 1", "X 2", … means the Nth film of franchise X in release order.
- Movies only. For shared titles, prefer the most famous film, lower the confidence and list the alternatives.
- Unreadable lines are still returned, with `title: null` and low confidence. No invented lines; ignore show-through from the back of the page.

Invalid JSON is retried once.

---

## 8. Matching rules (`internal/matcher`)

1. No title → **unresolved**.
2. Search Trakt with the title (20 results) and each alternative (10 results); de-duplicate.
3. Normalize titles: lowercase, accents folded, `&` → `and`, apostrophes dropped, other punctuation as spaces,
   number words and roman numerals as digits, leading article removed.
4. If no candidate's title matches, check the aliases of up to 3 relevant candidates with a fitting year
   (US "Sorcerer's Stone" vs Trakt's "Philosopher's Stone").
5. Decision: among candidates whose normalized title matches, a **unique exact-year** match wins. Without one,
   a **unique ±1-year** match is accepted (Trakt and Gemini sometimes differ by a year). If there is such a pick
   and Gemini's confidence is high → **matched**. Otherwise, with any candidates → **needs_review** (best one preselected);
   with none → **unresolved**.
6. Matched movie in the watched set → **already_watched**.
7. Same Trakt ID earlier on the page or on another page in the run → **already_watched**, with note "duplicate in notebook (p1 #5)".

Only `matched` and `approved` items are sent to Trakt.

---

## 9. CLI

| Command | Purpose |
|---|---|
| `n2t auth` | Trakt login (PKCE with a local callback, `--manual` to paste the redirect URL, `--device` with a secret) |
| `n2t search "title"` | Trakt candidates, with already-watched marks |
| `n2t add --trakt ID [-item N]` | Add one movie (asks first; refuses if already watched); `-item` resolves a problem |
| `n2t extract page.jpg` | Gemini reading of one photo (table or `-json`) |
| `n2t process page.jpg` | Read + match + store one page, no Trakt writes |
| `n2t pages` | Stored pages and totals |
| `n2t batch FOLDER` | Main workflow (below) |
| `n2t problems` | Lines that need attention (`-csv FILE`, `-skip N`) |

`n2t batch FOLDER`:
- Finds `1.jpg`, `2.jpg`, … (`.jpeg`/`.png`, any case) and warns about other files, duplicate numbers, gaps and HEIC.
- Reads and matches pages **in numeric order** and prints every line (✅ to add, ⏭ already watched/duplicate, ⚠️ problem).
- Each run re-reads all pages not yet on Trakt. Stored copies are cleared first, so duplicates are judged
  within one run. `-resume` skips pages already read, to continue after an interruption.
- Lists every movie to add and asks **once** (`-dry-run` previews, `-yes` skips the question).
- Before adding, it re-fetches the watched list, so an interrupted earlier run can't cause second plays. Adds go
  out in batches of 100. Each added, skipped or rejected movie is printed.
- Finally prints the problems list and writes `data/problems.csv`.

---

## 10. CI

`ci.yml` (push + PR):
- `go vet`, `golangci-lint`, `go test -race ./...`
- `go build` for linux/amd64 and linux/arm64
- gitleaks over the full git history

---

## 11. History

1. **Skeleton:** module, config, `.env.example`, `.gitignore`, Makefile, CI.
2. **Trakt client:** PKCE/device auth, token storage + refresh, search, watched, history. Tested with `httptest` fakes.
3. **Gemini extraction:** prompt + schema, image preparation, `n2t extract`.
4. **Store + matcher:** SQLite, matching rules, watched-set skipping, `n2t process` / `n2t pages`.
5. **Batch mode:** folder processing in page order, one confirmation, problems list.

A phone web UI and a cloud deployment were considered and dropped in favor of batch mode.

---

## 12. Test fixture: page 1

| # | Written | Match | Status |
|---|---|---|---|
| 1 | The Green Mile | The Green Mile (1999) | matched |
| 2 | Alive: The Miracles of the Andes | Alive (1993) | matched |
| 3 | I am Alive (documentary) | I Am Alive: Surviving the Andes Plane Crash (2010) | matched or needs_review |
| 4 | Harry Potter 1 | Harry Potter and the Philosopher's Stone (2001), Trakt 545 | already_watched |
| 5–11 | Harry Potter 2–8 | Chamber of Secrets (2002) … Deathly Hallows: Part 2 (2011) | matched |
| 12 | Sherlock Holmes 1 | Sherlock Holmes (2009), not the 2010 film of the same name | matched |
| 13 | Sherlock Holmes 2 | Sherlock Holmes: A Game of Shadows (2011) | matched |
| 14 | The Battle of Chernobyl (documentary) | The Battle of Chernobyl (Trakt: 2007) | matched |

These cases are unit tests in `internal/matcher`, run against a fake Trakt built from real search results.
The page photo itself is not in the repository.

---

## 13. Guardrails

- API only: no website automation or scraping.
- Never add a play for a movie that is already watched.
- Nothing is sent to Trakt without confirmation (the single question in `n2t batch`, or `-yes`; `n2t add` asks too).
- Never commit secrets, tokens, the database or photos.
- Keep dependencies minimal and pure Go.
