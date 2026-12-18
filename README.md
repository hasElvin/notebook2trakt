# notebook2trakt

Turn photos of handwritten movie lists (notebook pages) into "watched" entries on
[Trakt](https://trakt.tv), with an unknown watch date. Uses Gemini (free tier) to read
the handwriting and the Trakt API to match and add movies. Movies already in your
Trakt history are skipped.

> Work in progress. See [PLAN.md](PLAN.md) for the full spec and milestones.

## Setup

1. Install Go (version in `go.mod`).
2. `cp .env.example .env` and fill in:
   - `TRAKT_CLIENT_ID` from your Trakt API app. Add `http://localhost:8080/auth/callback`
     as a Redirect URI in the app settings.
   - `GEMINI_API_KEY` from <https://aistudio.google.com/apikey>.
3. `go run ./cmd/n2t auth` to connect your Trakt account. The token is stored in
   `data/trakt_token.json` (gitignored, mode 0600).

## Commands

```
n2t auth                    # Trakt login (PKCE; --manual to paste the redirect URL; --device needs a client secret)
n2t search "green mile"     # list Trakt candidates
n2t add --trakt <id>        # add one movie with unknown watch date (smoke test)
n2t extract page.jpg        # Gemini reading of one photo (table; -json for raw JSON)
n2t process page.jpg        # read + match + save a page for review (-page N, -replace); no Trakt writes
n2t pages                   # list stored pages (-show N for one page)
n2t serve                   # (milestone 5) web UI for your phone
```

## Development

```
make test    # go test -race ./...
make lint    # go vet + golangci-lint
make hooks   # gitleaks pre-commit hook (brew install gitleaks)
```

Secrets live only in `.env` (gitignored). CI runs gitleaks on every push.

## Privacy

Page photos are sent to Google's Gemini API. On the free tier Google may use
requests to improve its products. That's fine for this project's data
(handwritten movie titles), but don't send pages that contain anything else.
