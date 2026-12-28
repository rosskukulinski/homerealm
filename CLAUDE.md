# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

homerealm is a single Go binary that manages Minecraft Bedrock worlds as Docker containers, wrapping each one in its own Tailscale identity so it's reachable on the tailnet with zero port-forwarding. No database, no accounts of its own — state is one `worlds.json` file, and authorization is derived entirely from Tailscale identity at request time.

## Commands

All Go commands run from `app/` (that's the Go module root, not the repo root).

```bash
cd app
go build ./...                        # compile
go vet ./...                          # static checks
gofmt -l .                            # list unformatted files (should be empty); gofmt -w . to fix
go test ./...                         # full test suite
go test ./... -run TestName -v        # single test, verbose
go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out   # per-function coverage
go test -run '^$' -fuzz '^FuzzName$' -fuzztime 15s .   # fuzz one target
GOTOOLCHAIN=go$(sed -n 's/^go //p' go.mod) go run golang.org/x/vuln/cmd/govulncheck@v1.7.0 ./...   # as CI runs it; 0 reachable
go run .                              # run locally (see "Running locally" below)
```

CI (`.github/workflows/ci.yml`) has three independent jobs. `check` runs exactly: `gofmt -l .` (must be empty), `go vet`, `go build`, `go test` (with `-coverprofile`), then `shellcheck setup.sh cli/mc-world`, then a plain `docker build ./app`. The Docker step is skipped on same-repo PRs into `main`, because `publish.yml` already builds the image there; a broken Dockerfile on those PRs shows up only as a failed `Publish image` check, so treat that check as blocking. `govulncheck` runs the vulnerability scan (`go run golang.org/x/vuln/cmd/govulncheck@v1.7.0 ./...` from `app/`), and is the only job that also runs weekly on `main`. `fuzz` runs each fuzz target for 15s, one runner per target. Match all of that locally, including the `docker build`, before considering a change done. Coverage is informational, with no minimum: the job summary lists it per function, lowest first, and `coverage.out` is uploaded as the `coverage` artifact.

### When CI is red

- **Look at `main` first:** `gh run list --branch main --workflow ci.yml --limit 3`. If the same job fails there, your PR didn't cause it and a re-run won't fix it. Say so in the PR, link the failing `main` run, and link the issue or PR that fixes it. If there is none, open the issue.
- **When `main` is green again, merge it into your branch:** `git fetch origin && git merge origin/main`. Use a merge commit; never rebase or force-push. Resolve conflicts keeping both sides' intent, rerun the commands above, then push.
- **`govulncheck` can go red with no code change**, when a new advisory is published. CI scans with the Go version on the `go` line of `app/go.mod`, so a newer Go on your machine hides standard-library advisories. Run it with `GOTOOLCHAIN` set as shown above. A standard-library advisory is fixed by raising the `go` line in `app/go.mod` to the patched release; a dependency advisory by bumping that module.

### Running locally

`go run .` needs no Docker and no real Tailscale to serve the plain-HTTP LAN listener (`panelLAN`, default port 8090) — that always comes up first and independently of tsnet. Requests hitting it always resolve to the read-only `roleReader` (Tailscale identity requires a real tailnet connection), so it's fine for checking that templates render and routes exist, but it can't exercise anything gated behind `CanManage`. Set `DATA_DIR` and `HOST_DATA_DIR` to a scratch directory before running so it doesn't touch a real deployment's data.

To exercise `CanManage`-gated code paths (settings, console, backups, danger zone) without a live tailnet, write a test using the `requester` seam instead (see Testing below) — don't try to fake Tailscale identity against a running server.

### Building the Docker image with build provenance

The footer's build-info line (branch/commit/PR, separate from the hand-bumped `appVersion` constant) only populates when built with `-ldflags -X`, wired through Dockerfile `ARG`s:

```bash
docker build ./app \
  --build-arg BUILD_COMMIT=$(git rev-parse HEAD) \
  --build-arg BUILD_BRANCH=$(git branch --show-current) \
  --build-arg BUILD_PR=<number, if testing a PR>
```

`publish.yml` passes these automatically from GitHub Actions context on every build; a plain `docker build` with no args still works, it just shows no build-info line.

## Architecture

### State and control flow

- `worlds.json` (in `DATA_DIR`) is the only persistent record of what worlds exist — one `world` struct per world (name, port, mode, difficulty, owner, etc). `load()`/`save()` are the only accessors; nearly every mutating handler follows the same shape: `mu.Lock()` → `load()` → mutate → `save()` → `regen()` → `compose("up", "-d", ...)`. All three return errors that handlers must report as a 500 (`stateError()`) and stop on: only a *missing* `worlds.json` means "no worlds", and treating a damaged one as empty would overwrite every world's record. `save()` is atomic: it writes through `writeFileAtomic()` (temp file + rename), which keeps the file's owner and mode.
- `regen()` rewrites a **generated** `docker-compose.yml` (also in `DATA_DIR`) from `worlds.json` — this file is never hand-edited, and its header says so. It defines compose project `homerealm-worlds`, a project entirely separate from the panel's own docker-compose.yml/project (recreating the panel container never touches world containers, and vice versa).
- Player rosters and permissions are *not* in `worlds.json` — they're harvested from `docker logs mc-<name>` (regex on `"Player connected: ..."`) into per-world `players_seen.json`/`permissions.json` files under each world's own data directory. `permissions()` treats only a *missing* file as "everyone is a member"; a damaged one is an error, and `POST /permission/{name}` returns 500 without writing. Write it with `writeFileAtomic()`, which keeps the owner and mode the game container needs.

### Every world is two containers, not one

Each world gets a `tailscale/tailscale` sidecar (`ts-<name>`, its own tailnet node, hostname `mc-<name>`) plus the `itzg/minecraft-bedrock-server` container (`mc-<name>`) running with `network_mode: service:ts-<name>` — sharing the sidecar's network namespace rather than getting its own IP. This is why every world answers on the *same* Bedrock port (19132) over Tailscale: each has its own tailnet IP via its own sidecar, so there's no port collision to avoid. `ensureSidecar()` exists specifically to backfill this sidecar for worlds created before this model existed (Start/Restart call it defensively; New/Settings/Clone already regenerate the sidecar as part of normal creation).

The panel itself is *also* a tsnet node (joins the tailnet directly via the `tailscale.com/tsnet` library — no `tailscaled` needed on the host). `localClient` (a `*tailscale.com/client/local.Client`) is how the panel talks to its own embedded tailscaled: `WhoIs()` for request authorization, `Status()` for enumerating tailnet peers (used by `tailscaleIPs()` to look up each world's assigned IP by hostname).

### Authorization has no accounts — it's derived per-request

`requester(r) (login string, role)` resolves identity via `localClient.WhoIs(ctx, r.RemoteAddr)`. Three roles: `roleAdmin` (in `PANEL_ADMINS`, or everyone if that's empty), `roleUser` (any other identified tailnet login), `roleReader` (LAN listener, tagged nodes, or WhoIs failure — always read-only). `canManage(login, role, world)` is the one function that decides if a request may mutate a *specific* world (admin, or the owner). `authWorld()` is the standard guard at the top of every mutating per-world handler: it loads `worlds.json` itself, then 500 if that can't be read, 404 if the world doesn't exist, 403 if the caller can't manage it, otherwise returns the loaded list and the world.

`requester` is a package-level `var`, not a plain function — that's deliberate, so tests can stub identity without a live tailnet (see Testing below). Never try to fake Tailscale identity by hitting a *running* server from a test or script; there's no way to do that short of a real tailnet connection.

### Templates: three files, two page types, shared shell

`base.tmpl` + `list.tmpl` are parsed together as `listPage` (the `/` world list); `base.tmpl` + `world.tmpl` as `worldPage` (`/world/{name}`). Both page files define a `content` template that `base.tmpl` invokes via `{{template "content" .}}` — this is why you can't just open one `.tmpl` file and understand it; the two files being combined for a given page must be read together. `world.tmpl` additionally defines a `scripts` block (for the live-console/command JS) that overrides `base.tmpl`'s empty default `{{block "scripts" .}}{{end}}`; `list.tmpl` has no reason to define one.

No JS framework — vanilla JS throughout. Live status/CPU-RAM refresh is a 5s `fetch('/api/worlds')` poll (`poll()` in `base.tmpl`); the live console is Server-Sent Events (`GET /console/{name}`, tailing `docker logs -f`) rather than polling, since log tailing is inherently a push model.

### Testing conventions

`main_test.go`'s `setupTest(t)` wires a fresh temp `DATA_DIR` and returns `routes()`; `as(login, role)` stubs `requester` for the duration of the test (restored via `t.Cleanup`); `post()`/`get()` are thin `httptest` wrappers returning just the status code (write a raw `httptest.NewRequest`/`NewRecorder` directly, as `TestWorldDetailOwnerView` does, when you need the response body). `sendCommand` (the `docker exec ... send-command` call) is stubbed the same way as `requester` for tests that need to assert on console-command behavior without a real container.

Tests never run the real `docker`, even when it's installed: real deployments use the same `homerealm-worlds` compose project. Every docker call in `main.go` goes through the package-level `var startDocker` (via `dockerRun`, `dockerOutput` and `dockerCombined`); never call `exec.Command("docker", ...)` directly. `TestMain` makes `startDocker` refuse to run, points `bedrockLinksURL` at a closed local port, clears the package variables that hold Tailscale keys, and makes `background` (which runs `applyGamerules`) run inline so no goroutine outlives its test. `setupTest` then installs a fake with no containers. To control docker's replies or assert on its arguments, call `d := stubDocker(t, reply)` after `setupTest` and check `d.calls`, as `TestStartRestart` does; `noContainers` and `healthyWorlds` are ready-made replies.

Handlers that only shell out to `docker`/`docker compose` and don't check the result (`docker()`, `compose()` helpers) are deliberately fire-and-forget — they log and move on, never fail the HTTP request. This means a failed `docker` call won't show up in a status code: tests of auth/validation can assert on the code alone (403/400/302), but a test of what a handler does to containers must assert on the recorded `docker` arguments.

`fuzz_test.go` holds native Go fuzz targets for input the panel doesn't control (container logs, `worlds.json`, form values, the `Origin` header). Their `f.Add` seeds run in every plain `go test`; the CI `fuzz` job lists targets by name, so add new ones there too. When fuzzing fails, Go writes the input to `app/testdata/fuzz/` — commit it with the fix as a regression case. Targets must not reach `docker` or the network.
