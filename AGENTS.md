# AGENTS.md

Guidance for AI coding agents (Claude Code, and any tool that reads
`AGENTS.md`) working in this repo. Humans: see [CONTRIBUTING.md](CONTRIBUTING.md).

The detailed, canonical guidance — architecture, control flow, the
two-containers-per-world model, per-request authorization, template layout,
and testing seams — lives in **[CLAUDE.md](CLAUDE.md)**. Read it first; this
file is the short vendor-neutral entry point and points there so both Claude
and other agents get the same instructions without drift.

## Definition of done

A change is complete only when all of these pass. Run them before proposing a
diff — don't hand back work that fails CI. Go commands run from `app/`:

```bash
cd app
gofmt -l .                                              # must be empty
go vet ./...
go build ./...
go test ./...                                           # CI adds -coverprofile=coverage.out; no minimum
go test -run '^$' -fuzz '^FuzzName$' -fuzztime 15s .     # if you touched code a fuzz target covers
GOTOOLCHAIN=go$(sed -n 's/^go //p' go.mod) go run golang.org/x/vuln/cmd/govulncheck@v1.7.0 ./...   # as CI runs it; 0 reachable
cd .. && shellcheck setup.sh cli/mc-world               # if you touched shell
docker build ./app                                      # if you touched the build/Dockerfile
```

On same-repo PRs into `main`, CI skips its Docker build because the
`Publish image` workflow already builds the image. Treat a failed
`Publish image` check as blocking.

## When CI is red

- **Look at `main` first:** `gh run list --branch main --workflow ci.yml --limit 3`.
  If the same job fails there, your PR didn't cause it and a re-run won't fix
  it. Say so in the PR, link the failing `main` run, and link the issue or PR
  that fixes it. If there is none, open the issue.
- **When `main` is green again, merge it into your branch:**
  `git fetch origin && git merge origin/main`. Use a merge commit; never
  rebase or force-push. Resolve conflicts keeping both sides' intent, rerun
  the commands above, then push.
- **`govulncheck` can go red with no code change**, when a new advisory is
  published. CI scans with the Go version on the `go` line of `app/go.mod`,
  so a newer Go on your machine hides standard-library advisories. Run it
  with `GOTOOLCHAIN` set as shown above. A standard-library advisory is fixed
  by raising the `go` line in `app/go.mod` to the patched release; a
  dependency advisory by bumping that module.

## Things to get right (the common traps)

- **Module root is `app/`, not the repo root.** All Go tooling runs there.
- **No new frameworks.** Vanilla `net/http`, `html/template`, and plain JS. Don't add a web framework, ORM, or JS build step.
- **Auth is derived per request** from Tailscale identity — there are no accounts. `authWorld()` guards every mutating per-world handler. Don't invent a session/cookie layer.
- **Tests never run the real `docker`.** Every docker call goes through the `startDocker` package-level `var`; don't call `exec.Command("docker", ...)` directly. In tests, use `stubDocker` to fake replies and check arguments, and stub `requester` and `sendCommand` the same way. Never fake Tailscale identity against a running server.
- **Templates come in pairs.** `base.tmpl` + `list.tmpl` render the list page; `base.tmpl` + `world.tmpl` render the detail page. Read both files of a pair together — neither is complete alone.
- **`html/template` escaping is a security control**, not a formatting nicety. Never assemble HTML by concatenation.
- **Security-sensitive by nature** — the panel drives the Docker daemon and authorizes by network identity. When in doubt about an auth, injection, or CSRF question, prefer the conservative choice and call it out. See [SECURITY.md](SECURITY.md).

## Etiquette

- Keep diffs small and focused; match the surrounding style.
- Open or reference an issue for non-trivial changes.
- Don't commit secrets, generated `worlds.json`/compose files, or the built binary (they're git-ignored for a reason).
- If you update the build/test workflow or these conventions, update
  `CLAUDE.md` and `AGENTS.md` together so they stay in sync.
