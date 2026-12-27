# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

Gitea is a self-hosted Git service written in Go, with server-rendered Go HTML templates plus a Vite-built TypeScript/Vue frontend. Project-specific coding conventions live in `AGENTS.md`; detailed area guides live in `docs/` (`development.md`, `testing.md`, `guidelines-backend.md`, `guidelines-frontend.md`, `guidelines-refactoring.md`). Read the matching `docs/` guide before changing an area.

## Commands

```bash
make build                 # build frontend + backend → ./gitea (SQLite compiled in by default, no build tags needed)
make watch                 # rebuild frontend + backend on change (or watch-frontend / watch-backend)
make fmt                   # format Go and templates (required before committing)
make lint                  # everything; scoped: lint-go, lint-js, lint-css, lint-templates
make lint-backend-fix      # auto-fix Go/editorconfig; lint-frontend-fix for JS/CSS
make tidy                  # after go.mod changes
make generate-swagger      # after API changes; swagger-validate / swagger-check
make test-backend          # unit tests (SQLite)
make test-backend#TestName # single unit test
go test -run '^TestName$' ./modulepath/   # single unit test directly
make test-frontend         # Vitest browser mode
pnpm exec vitest <path-filter>   # single frontend test file
make test-integration      # integration tests (SQLite by default; GITEA_TEST_DATABASE=mysql|pgsql|mssql)
make test-integration#TestName
make test-e2e              # Playwright e2e tests
GITEA_TEST_E2E_FLAGS='<filepath>' make test-e2e   # single e2e file
make test-migration        # migration tests
make generate              # go generate (after changing generated sources)
```

Gitea runs in development with `GITEA_RUN_MODE=dev ./gitea web` (the `dev` run mode relaxes a few safety checks; without the `bindata` build tag, templates and assets are served from disk). During frontend work, run `make watch-frontend` to start the Vite dev server and `make watch-backend` for the Go server; the Go server discovers the Vite port from `public/assets/.vite/dev-port` and proxies asset requests to it. The standardized UI component gallery is at `/devtest`.

## Architecture

Backend dependency direction is strictly one-way:

```text
cmd → routers → services → models → modules
```

- `cmd/` — CLI subcommands (`web`, `serv`, `hooks`, `doctor`, `admin`, ...). `main.go` just delegates to `cmd.NewMainApp`.
- `routers/` — HTTP handlers only: parse request, call services, render response. Split into `routers/api/v1` (REST API, swagger-documented, modelled on the GitHub API), `routers/api/packages` (package-registry protocols), `routers/web` (HTML pages), `routers/private` (internal endpoints used by git hooks/SSH), `routers/install`. Shared middleware lives in `routers/common`.
- `services/` — all business logic. Web and API handlers must share services so behavior stays identical. `services/context` holds the per-request context passed to handlers.
- `models/` — XORM models and DB operations. `models/db` is the base layer (engine, transactions via `db.WithTx`/`db.WithTx2`, pagination, contexts); `models/fixtures` is test data.
- `modules/` — broadly reusable packages with minimal internal deps: `modules/setting` (config parsing from `app.ini`), `modules/git` (wraps the git CLI), `modules/web`, `modules/templates`, `modules/markup`, `modules/auth`, `modules/storage`, etc.
- `modelmigration/` — schema migrations, versioned per release.
- `templates/` — Go `html/template` files. `web_src/` — unbuilt JS/CSS/Vue sources; `public/assets/` — Vite output (gitignored JS/CSS/fonts produced by `make frontend`; `public/assets/img/svg` holds generated SVG icons).

Other backend notes:

- Routing uses chi; config is `modules/setting` plus `custom/conf/app.example.ini`; storage/config options must be added to both (see `docs/development.md`).
- Repository units store per-unit settings as JSON in `repo_unit.config` rather than as columns, avoiding migrations.
- API request/response structs live in `modules/structs/` and must be registered in `routers/api/v1/swagger/`.
- New persisted-struct changes need a migration in `modelmigration/`.

Frontend:

- Pages are Go templates. Interactive behavior is plain TypeScript feature modules in `web_src/js/features/` wired from `web_src/js/index.ts` at page load, plus Vue 3 components in `web_src/js/components/` (no JSX) and web components in `web_src/js/webcomponents/`. `web_src/js/iife.ts` is the blocking entry preloading globals/jQuery.
- Styling is Tailwind (with `tw-` prefixed utilities) on top of a vendored, hard-forked Fomantic-UI. Prefer Tailwind utilities and `gt-`/`g-` helpers over new Fomantic usage; do not mix Vue and Fomantic-UI.
- `vite.config.ts` builds entries into `public/assets`, emits `public/assets/.vite/manifest.json` used by Go to resolve hashed assets, and in dev writes `.vite/dev-port` for the Go reverse proxy.

Request lifecycle: `cmd/web` → `routers.InitWebInstalled` initializes git, settings, models, services → chi router + middleware → router handler → service → model → template/JSON response. Asynchronous work (webhooks, actions jobs, mirrors, mail, …) is handed to worker-pool queues from `modules/queue`; `services/task` runs long-running migration tasks. Git hooks and SSH call back into the `routers/private` HTTP endpoints (handled by `services/githook` etc.) to check permissions and trigger side effects.

Testing layout: unit tests sit next to code (`*_test.go`); integration tests are in `tests/integration/` and exercise a real DB via `GITEA_TEST_DATABASE`; e2e tests are in `tests/e2e/`; migration tests in `tests/integration/migration-test/` and `modelmigration/`. Recorded API fixtures for migration tests live in `_mock_data/` directories.
