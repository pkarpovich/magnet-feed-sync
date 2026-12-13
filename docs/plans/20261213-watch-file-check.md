# Watch file check before publish

## Overview

The watcher publishes every new matching search result as `tuclaw.releases.found.<watch_id>`, and the tuclaw agent wakes on each one. Fake releases copy the real film title, so a title regex cannot tell them apart: over four months the agent saw about 13 fakes under at least 7 group names (FLUX, EZTV, NeoNoir/NTb, CAKES, 720HD, ETHE, "HD Pre.Multi", ESP). Its defence today is to add the group name to the watch's `exclude_regex`. A new watch starts with an empty regex, so the first fake always wakes the agent, and `AMZN`/`FLUX` in a regex also hide real web releases after the digital release (FLUX is a real group too).

Every measured fake has the same shape: the torrent holds an executable or a small disk image and no video. qBittorrent can list the files of a torrent from its metadata without downloading it (`POST /api/v2/torrents/fetchMetadata`). This change lets a watch carry a file-path pattern, `exclude_files_regex`, set by the agent. Before publishing, the watcher fetches the file list of each new result and drops the result when any file path matches. A dropped result is remembered with the pattern that dropped it, so a later pattern change re-evaluates it.

**Non-goals:**
- No built-in rule. The service has no list of bad extensions and no size threshold: the pattern comes from the agent per watch, empty means no check.
- No dedup by title, btih or file content. All three were measured and rejected (below).
- No inspection of the seed run of a new watch: it stays silent and marks everything seen, as today.
- No inspection on `POST /api/search` (ad-hoc) and no file check on `POST /api/watches/{id}/search` (it stays a pre-inspection preview).
- No deferral of results to a later cycle, no inspection queue, no worker pool, no btih cache, no new env variables.
- No change to the download paths (`/api/files`, `/api/downloads`) or to the agent's own pre-download check.
- No `unverified` marker for rows cut from the payload by the existing 10-item / 8 KB limit.

**Rejected alternatives:**
- Dedup by normalized title: it would have hidden a real Godzilla Minus Zero release behind an earlier fake with the same title.
- Dedup by btih: 4 of 79 historical wake-ups, every fake re-upload has its own btih.
- Dedup by file length and piece hashes: 2 of 7 measured fakes share a file, the rest were rebuilt per upload; hybrid torrents do not expose v2 piece layers without downloading.
- A hardcoded rule ("lone executable, or a disk image under 4 GiB"): the agent found a new fake shape (`.iso`) during the analysis, and with an external pattern it adds such a shape without a release of this service.
- One service-wide pattern: one typo would break every watch, and a single watch may need to keep `.iso` (a Blu-ray watch).
- Shadow mode (inspect, log, still publish) first: fakes arrive at about 3 a month, so a useful measurement takes months while the title regex keeps hiding real releases; the reject list stored per watch gives the same visibility.
- Writing rejects into `watch_seen`: `INSERT OR IGNORE` with no pattern makes a reject permanent, so loosening the pattern would never bring a result back.

## Skills to invoke

Load each skill below with the Skill tool and follow its conventions before implementing any task in this plan.

- `go` - signature, visibility, method-vs-helper and comment conventions for all Go code in this change

## Context (from discovery)

- `app/watcher/engine.go` - `Evaluate` (search + include/exclude on title + delta against `watch_seen`), `runWatch`, `applyEffects` (seed branch, empty-delta branch, then `Publish`, `notify`, `MarkSeen` in that order), `delta`. `Evaluate` is also called by the two HTTP search routes (`app/http/client.go` `runSearch`), so nothing that calls qBittorrent may go there.
- `app/watcher/source.go` - `Watch` and `SearchResult`; `SeenKey()` is `source + "\x00" + external_id`.
- `app/watcher/jackett.go` - `externalID` (host/t from the page URL, else the GUID, which for TGx/TPB is a full magnet URI), `downloadURL` (item link or enclosure, rewritten to the public Jackett URL; it carries `JACKETT_API_KEY` in its query).
- `app/watcher/extto.go` - `ExttoSource.Magnet(ctx, torrentID, query)`: a magnet costs a signed POST under tokens taken from a FlareSolverr-solved search page, and may need one more search to get tokens.
- `app/watcher/publisher.go` - payload `{watch_id, watch_rev, found_at, total, matched, new_total, new[]}`, `new` items `{source, id, title}`, capped at 10 items and 8192 bytes.
- `app/watch-store/repository.go` - `watches` and `watch_seen` (migration `app/migrations/20260812093000-add-watches.sql`), `MarkSeen` with `INSERT OR IGNORE`, `Update` bumps `rev` on every change, schema verification at startup.
- `app/http/client.go` - `watchRequest {id, queries, sources, include_regex, exclude_regex, expires_at}`, `applyWatchRequest`, `validateSearchParams`, `handleWatch`, `handleSearch`, `runSearch`.
- `app/download-client/qbittorrent/client.go` - wraps `github.com/autobrr/go-qbittorrent` v1.16.0. The library has no `fetchMetadata` method. `GetHTTPClient()` returns its `*http.Client` with the cookie jar that `LoginCtx` fills, so a raw request through it carries the WebUI session. Add errors are already redacted with `utils.RedactURL` inside this package.
- `app/main.go` - one qBittorrent client (`dClient`) is built and shared; the engine is built from `watcher.EngineDeps{Sources, Store, Publisher, Messages}`; `sources.extto` is the only magnet resolver.
- Tests: `go test ./...` in CI (`.github/workflows/ci.yml`). Migrations: `sql-migrate`, files under `app/migrations/`, applied by `go run ./cmd/migrate`.

## Development Approach

- **testing approach**: Regular (code first, then tests in the same task)
- complete each task fully before moving to the next
- make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** for code changes in that task
  - tests cover both success and error scenarios
- **CRITICAL: all tests must pass before starting next task** - no exceptions
- **CRITICAL: update this plan file when scope changes during implementation**
- maintain backward compatibility: a watch without `exclude_files_regex` behaves exactly as today, and the payload shape only gains an optional field

## Code-Quality Rules (verify before marking each task complete)

These supplement the project's CLAUDE.md. Copied from the `go` skill's Hard rules.

**Signatures:**
- No function or method has 4+ parameters; `ctx context.Context` does not count. Past the budget, use an options struct (`type fooOpts struct { ... }`).
- No function or method has 4+ return values; split into single-purpose functions or return a struct.
- Adjacent same-type parameters (`oldLine, newLine int`) are a swap hazard - put them on a struct.

**Methods vs standalone helpers:**
- A function called only from methods of a single struct is a method on that struct. The calling pattern decides, not field access.
- Standalone helpers are only for: constructors/entry points (`New...`, `Parse...`, `Decorate...`), utilities shared by multiple unrelated types, and tiny cross-cutting helpers.
- Before adding a standalone helper, walk its callers; if every caller is a method of one type, make it a method.

**Visibility (private by default):**
- Lowercase identifiers by default; export only when an out-of-package caller exists.
- Exception: a method called by other structs in the same package may be exported for inter-component API clarity. Methods only, not types, functions, constants or variables.
- Before exporting a new identifier, grep for cross-package callers; if none, lowercase it.

**Comments (default: none):**
- Default to no comments; add one only when the WHY is non-obvious (a hidden invariant, a workaround, surprising behavior).
- Being exported is not a reason to comment. A godoc comment is for an identifier with a caller in another package AND something to say that the name does not; it starts with the name.
- A comment never describes what self-evident code does, and a routine helper gets no paragraph.

**Per-task gate (before marking a checkbox `[x]`):**
1. `gofmt -s`/`goimports` clean, `golangci-lint run` zero issues, `go test ./... -race` passes.
2. Grep new code for the rules above: `grep -nE '^func.*\(.*,.*,.*,.*\)'` for 4+ params (excluding `ctx`); for each new standalone helper confirm a non-method caller; for each new exported identifier confirm a cross-package caller.
3. Only after 1-2 pass: mark complete.

## Testing Strategy

- **unit tests** for every task; no e2e suite exists for the backend.
- qBittorrent is never called in tests: the metadata client is tested against an `httptest.Server` that plays the WebUI (login, 202 then 200, 403 session expiry, 400, a deadline).
- The engine is tested with fake file lister and fake magnet resolver implementations of its consumer-side interfaces and the existing `fakeStore` in `app/watcher/engine_test.go`. The HTTP tests build the engine with `mockWatchStore` in `app/http/client_test.go`; both fakes get the new store methods in the task that extends the interface.

## Progress Tracking

- mark completed items with `[x]` immediately when done
- add newly discovered tasks with ➕ prefix
- document issues/blockers with ⚠️ prefix
- keep plan in sync with actual work done

## Solution Overview

The check runs in `applyEffects`, after the seed branch and the empty-delta branch, only when the watch's `exclude_files_regex` is non-empty. It splits the new results into three groups: rejected (dropped silently), verified (published as today) and unverified (published with `unverified: true`). Rejects live in their own table with the pattern that produced them; they are not written to `watch_seen`. Because a rejected result is not in `watch_seen`, it reappears in the delta on every cycle; the engine then finds a reject with the current pattern and drops it again without any qBittorrent call. When the pattern changes, the stored pattern differs and the result is inspected again.

The lookup goes through a consumer-side interface in the watcher package, implemented by the existing qBittorrent client package. qBittorrent lookups cannot be cancelled (no cancel endpoint in any qBittorrent release), so the engine starts at most a fixed number of lookups per cycle across all watches and gives each a fixed timeout. A result that cannot be inspected (no source to inspect, cap reached, timeout, qBittorrent error) is published as unverified, never held back: search results can disappear before the next cycle.

## Technical Details

**Schema** (one migration):
- `watches.exclude_files_regex TEXT NOT NULL DEFAULT ''`.
- New table `watch_file_rejects (watch_id TEXT NOT NULL, source TEXT NOT NULL, external_id TEXT NOT NULL, title TEXT NOT NULL, pattern TEXT NOT NULL, matched_path TEXT NOT NULL, rejected_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP, PRIMARY KEY (watch_id, source, external_id))`. A reject write is an upsert that replaces `pattern`, `matched_path`, `title` and `rejected_at`.

**Watch field:** `Watch.ExcludeFilesRegex string`. API field `exclude_files_regex` on `POST /api/watches`, `PATCH /api/watches/{id}`, `GET /api/watches` and `GET /api/watches/{id}`. PATCH semantics as `exclude_regex`: an omitted field keeps the value, `""` clears it. A non-empty value must compile (`regexp.Compile`), else `400`. `POST /api/search` answers `400` when the field is present and non-empty.

**Matching:** the pattern is matched with `MatchString` against every file path exactly as qBittorrent reports it (relative path, folder included for a multi-file torrent). Any match rejects the result; the first matching path is stored as `matched_path`. An empty pattern never reaches the matcher: empty means "no check" (an empty regexp matches every path).

**Metadata lookup contract** (qBittorrent package):
- Method on the existing client: `FetchFiles(ctx context.Context, source string) ([]string, error)`.
- `source` is a magnet URI, an http(s) `.torrent` URL or a 40-char hex infohash; it is sent as the form field `source` of `POST {QBITTORRENT_URL}/api/v2/torrents/fetchMetadata` through `GetHTTPClient()`.
- Session: call `LoginCtx` when the jar has no cookie for the host; on a `403` answer log in once and retry the same request once.
- Polling: `202` means metadata is still being fetched; repeat the same POST every 2 s with the same session until `200` or the context deadline. qBittorrent 5.3.1 accepts a repeated request for the same source and answers from its pending set. A `200` body is JSON with an `info` object, and qBittorrent's serializer emits `info.files[].path` for single-file torrents too. Any other status, an undecodable body, a missing or empty `info.files`, or a blank path is an error.
- Errors carry neither `source` nor the response body, not even redacted: `utils.RedactURL` only masks secret query parameters and returns a magnet or an ordinary URL verbatim. An error names the step and the HTTP status only.
- No cancel: on deadline the function returns the context error. qBittorrent keeps the lookup pending; a late success clears it, a dead swarm stays pending until qBittorrent restarts.

**Source to inspect** (engine side):
- `jackett`: `ExternalID` when it starts with `magnet:` (TGx/TPB GUIDs); else `DownloadURL` when non-empty (magnet or `.torrent` URL); else nothing. A failed lookup is not retried with the other form.
- `extto`: `ExttoSource.Magnet(ctx, ExternalID, Query)`; an error means nothing.
- Nothing to inspect -> unverified.

**Limits** (package constants in the watcher, not env): at most 10 inspection attempts per watcher cycle across all watches, counted by the engine for the whole `RunCycle`. An attempt is counted before the ext.to magnet resolution starts, so a failing resolution also uses the budget. Each attempt, magnet resolution included, runs under its own 45 s child context. Over the cap -> unverified.

**Engine flow in `applyEffects`** for a watch with a pattern and a non-empty delta:
1. Load the watch's rejects. A failed read: inspect as if there were no rejects, and join the error into the run status.
2. For each new result: a reject with the same pattern -> drop; otherwise inspect (subject to the cap) -> rejected / verified / unverified. A child-context timeout or any lookup error -> unverified. A cancelled parent context (shutdown) -> stop and return without publish, notify or `MarkSeen`, like the existing shutdown check in `runWatch`.
3. Write each reject (upsert) as it is decided. A failed write still drops the result, and the error joins the run status.
4. Survivors = verified + unverified, in the original order. No survivors -> return without publish, notify or `MarkSeen`.
5. Publish, notify and `MarkSeen` the survivors, as today.
- A nil file lister: rejects with the same pattern still drop their results; every other new result is unverified.
- `RunOutcome` gains `Unverified map[string]struct{}` keyed by `SeenKey`. `applyEffects` works on its local copy of the outcome: it replaces `New` with the survivors and fills `Unverified`; `Raw` and `Matched` stay as they are, so the payload's `total` and `matched` keep their meaning and the NATS message id is built from the survivors. `Evaluate` and the HTTP routes never fill `Unverified`.

**Payload:** `payloadItem` gains `unverified bool` with `json:"unverified,omitempty"`, set from `RunOutcome.Unverified`.

**Telegram line:** `watchHitMessage` lists survivors only; it is not changed otherwise.

**Read API:** `GET /api/watches/{id}` adds `file_rejects: [{source, id, title, pattern, matched_path, rejected_at}]`, newest first, so the agent can see what was dropped and why. It is a history: a row stays after the pattern is cleared or changed until a later inspection replaces it, and a changed pattern only re-evaluates a result that the source returns again.

**Search preview:** `POST /api/watches/{id}/search` stays pre-inspection. A rejected result is not in `watch_seen`, so the preview lists it as `new` on every call; the README says so, and says the preview `new` flag is not a way to recover results cut from a payload.

**Logging:** one info line per reject (`watch_id`, `source`, `title`, `matched_path`), one warn line per unverified result (`watch_id`, `source`, `title`, short reason: `no source`, `cap`, `timeout`, `qbittorrent`). No line carries the external id (a Jackett id can be a full magnet), a magnet, a `.torrent` URL or an error body.

## What Goes Where

- **Implementation Steps**: code, migration, tests and docs in this repository.
- **Post-Completion**: the tuclaw agent's skill and its existing watches, deployment checks.

## Implementation Steps

### Task 1: Schema and store for the file pattern and the rejects

**Files:**
- Create: `app/migrations/<timestamp>-add-watch-file-rejects.sql` (via `sql-migrate new add-watch-file-rejects`)
- Modify: `app/watcher/source.go`
- Modify: `app/watch-store/repository.go`
- Modify: `app/watch-store/repository_test.go`

- [x] add the migration from Technical Details (Up adds the column and the table; Down drops the table and the column)
- [x] add `ExcludeFilesRegex` to `watcher.Watch` and a `FileReject` type in the watcher package (`Source`, `ExternalID`, `Title`, `Pattern`, `MatchedPath`, `RejectedAt`)
- [x] repository: read and write `exclude_files_regex` everywhere `exclude_regex` is handled (create, update, scans, `requiredColumns`)
- [x] repository: add `watch_file_rejects` to the table loop of `verifySchema` and its columns to `requiredColumns`
- [x] repository: `FileRejects(watchID string) ([]watcher.FileReject, error)` ordered by `rejected_at` descending, and `RejectFile(watchID string, r watcher.FileReject) error` as an upsert. Nothing calls them yet; the engine interface changes in task 3
- [x] tests: round-trip of the new field through create/update/get; update bumps `rev`; reject upsert replaces pattern and path; newest first; rejects of one watch are not returned for another; migration applies on an existing database with watches; schema verification fails without the new table
- [x] run tests - must pass before task 2 (golangci-lint not installed for active Go version; gofmt and go test -race pass)

### Task 2: Metadata lookup in the qBittorrent client

**Files:**
- Modify: `app/download-client/qbittorrent/client.go`
- Modify: `app/download-client/qbittorrent/client_test.go`

- [x] add `FetchFiles(ctx, source)` with the contract in Technical Details (login when no cookie, 403 -> one re-login and retry, 202 -> poll every 2 s, 200 -> paths from `info.files[].path`)
- [x] errors name the step and the status only, never the source or the body
- [x] tests against an `httptest.Server`: 202 then 200 multi-file; 200 single-file (one `files` entry); 200 with missing or empty `files` -> error; 403 then success after re-login; 403 twice -> error; 400 -> error; deadline while 202 -> context error; no error text contains the source (test with a magnet and with a URL carrying `apikey=`)
- [x] run tests - must pass before task 3 (golangci-lint unavailable for active Go version; gofmt, vet and go test -race pass)

### Task 3: Inspection in the engine

**Files:**
- Modify: `app/watcher/engine.go`
- Modify: `app/watcher/engine_test.go`
- Modify: `app/http/client_test.go`

- [x] consumer-side interfaces in the watcher package: a file lister (`FetchFiles(ctx, source string) ([]string, error)`) and a magnet resolver (`Magnet(ctx, torrentID, query string) (string, error)`); both optional in `EngineDeps`
- [x] extend the `watchStore` interface with the two reject methods from task 1, and add them to `fakeStore` (`app/watcher/engine_test.go`) and `mockWatchStore` (`app/http/client_test.go`) in this task, so the whole module still compiles
- [x] add `Unverified map[string]struct{}` to `RunOutcome`
- [x] the per-cycle attempt counter lives on the engine and is reset at the start of `RunCycle`
- [x] implement the flow in Technical Details inside `applyEffects`, after the seed and empty-delta branches; compile the file pattern through the existing regex cache
- [x] tests: empty pattern -> no lookup and today's behaviour; seed run -> no lookup; matching path -> not published, not marked seen, reject stored; same result next cycle with the same pattern -> no lookup, still dropped; pattern changed -> inspected again and published when clean; lookup error / no source / cap reached / child timeout -> published and listed in `Unverified`; a failing ext.to resolution uses the budget; parent context cancelled -> nothing published or marked; reject read failure -> inspected, status carries the error; reject write failure -> still dropped, status carries the error; nil lister -> cached rejects drop, the rest unverified; all rejected -> no publish, no notify, no `MarkSeen`; a Jackett magnet GUID is used before `DownloadURL`; the published outcome keeps the original `Raw` and `Matched`
- [x] run tests - must pass before task 4 (golangci-lint unavailable; gofmt, vet and go test -race pass)

### Task 4: Payload flag

**Files:**
- Modify: `app/watcher/publisher.go`
- Modify: `app/watcher/publisher_test.go`

- [x] add `unverified,omitempty` to `payloadItem`, set from `RunOutcome.Unverified`
- [x] tests: verified items carry no `unverified` key; unverified items carry `true`; the 10-item and 8 KB limits still hold
- [x] run tests - must pass before task 5 (golangci-lint unavailable; gofmt, vet and go test -race pass)

### Task 5: HTTP API

**Files:**
- Modify: `app/http/client.go`
- Modify: the HTTP test file that covers the watch routes

- [x] `exclude_files_regex` in `watchRequest`, `applyWatchRequest`, validation (`regexp.Compile` on a non-empty value) and every watch response
- [x] `POST /api/search` answers `400` for a non-empty `exclude_files_regex`
- [x] `GET /api/watches/{id}` returns `file_rejects` as in Technical Details
- [x] tests: create with the field, PATCH omitted keeps, PATCH `""` clears, invalid regex `400`, ad-hoc search with the field `400`, `file_rejects` listed newest first
- [x] run tests - must pass before task 6 (golangci-lint unavailable; gofmt, vet and go test -race pass)

### Task 6: Wiring

**Files:**
- Modify: `app/main.go`
- Modify: `app/main_test.go` if it builds the engine

- [ ] pass `dClient` as the file lister and `sources.extto` as the magnet resolver into `watcher.EngineDeps`; keep a nil interface, not a typed nil pointer, when ext.to is disabled
- [ ] tests: the existing main/wiring tests still pass; a nil ext.to source leaves the resolver nil
- [ ] run tests - must pass before task 7

### Task 7: Verify acceptance criteria

- [ ] a watch without `exclude_files_regex` publishes exactly as before (payload, Telegram line, `watch_seen`)
- [ ] a rejected result never reaches NATS, Telegram or `watch_seen`, and is visible in `file_rejects`
- [ ] no qBittorrent call happens from `POST /api/search` or `POST /api/watches/{id}/search`
- [ ] no log line or error contains a magnet, a `.torrent` URL or the Jackett API key
- [ ] run full test suite: `go test ./... -race`
- [ ] `golangci-lint run` zero issues

### Task 8: [Final] Update documentation

- [ ] README.md: the watch API field `exclude_files_regex`, `file_rejects` as a history, the payload `unverified` flag, the per-cycle limits, and that the search preview's `new` flag is pre-inspection
- [ ] CLAUDE.md: the watcher's inspection step and why rejects are not in `watch_seen`; the qBittorrent client's `FetchFiles` contract next to the existing add-path notes
- [ ] move this plan to `docs/plans/completed/`

## Post-Completion

**tuclaw agent (its own skill, not this repository):**
- set a default `exclude_files_regex` in every new watch and PATCH the active ones; the starting pattern from the measured fakes is `(?i)\.(exe|msi|scr|lnk|bat|cmd|com|pif|vbs|ps1|iso|img)$`, with `iso|img` left out for a watch that wants Blu-ray images
- remove `FLUX` and `AMZN` from the active watches' `exclude_regex` once the check is deployed
- read `unverified: true` as "not checked": run its own `qbt.sh inspect` before any download, as today

**Deployment checks:**
- qBittorrent on the NAS must reach the public Jackett URL for `.torrent` links; if it cannot, Jackett results without a magnet GUID stay unverified (watch the `qbittorrent` unverified reason in the logs)
- the re-login on `403` has not been tried against the NAS qBittorrent
- after deploy, watch the count of unverified results per cycle and the qBittorrent memory for a week: a lookup of a dead swarm stays pending inside qBittorrent until it restarts
