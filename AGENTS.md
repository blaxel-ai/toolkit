# AGENTS.md

<!-- org-standards:begin (managed by blaxel-ai/devstack, edits inside this block are overwritten) -->

## Company guardrails

These rules apply to every agent and every human working in a blaxel-ai repository. They win over anything else in this repo's AGENTS.md. If a task needs to break one, stop and ask a human first.

### Network

- Never bind a server to `0.0.0.0` or `::` by default. Default to `127.0.0.1`, and make a wider bind an explicit, documented setting.
- Never expose an API, admin page, debug endpoint, metrics endpoint or dev server without authentication by default. Open access must be an explicit opt-in, reviewed in the PR.
- Never disable TLS verification, CORS checks or auth middleware to make something work.

### Secrets and data

- Never commit secrets, tokens, keys or `.env` files. Read secrets from the environment or the secret manager.
- Never print secrets or customer data (emails, workspace or sandbox names, hostnames, headers, tokens) in logs, errors, PRs or chat. Log opaque IDs, and strip newlines from user input before logging it.
- Never forward platform credentials (Blaxel API keys, JWTs, proxy tokens, webhook secrets) to customer workloads, other tenants or API responses. Strip them at the boundary, verify the TLS peer before sending a token, and keep secrets out of `repr`/`str`.
- Never read `.env` or `.env.*` files unless a human asks for that exact file.

### Dev environment

- To test a PR on dev in a repo with `.github/workflows/deploy-to-dev.yml`, add the `deploy-to-dev` label instead of merging into `develop` by hand. How it works and when it can't: `.org-standards/deploy-to-dev.md`.

### Changes

- Never push to `main` or `master` directly. Work on a branch and open a PR.
- Never force-push a shared branch or rewrite its history.
- Never run destructive commands (dropping data, deleting cloud resources, `git reset --hard` on shared work) without a human's explicit go-ahead.
- Never add a dependency without checking it is maintained and needed.
- Every fix ships a regression test that CI actually runs: add new packages to the test list, give Linux-only tests a build tag, and do not stub the code under test.
- Docs and README examples run as written: handle the error path, state version requirements, use the real API names.
- A version bump updates `CHANGELOG` (every released version, with upgrade notes) and the lockfile in the same PR.
- `AGENTS.md` is the only place for agent rules: `CLAUDE.md` is a real file that imports it with `@AGENTS.md` (not a symlink), there are no Cursor- or Claude-only rule files, and `AGENTS.md` stays under 32 KiB so Codex reads all of it.
- When a repo has `.github/workflows/actions.lock` and you add a workflow or change a `uses:` line, run `gh actions-lock` (install: `gh extension install github/gh-actions-lock`) and commit the lockfile.

<!-- org-standards:end -->

Guidance for AI agents working in the Blaxel toolkit repository.

## What this repo is

`github.com/blaxel-ai/toolkit` is the Blaxel CLI (`bl` / `blaxel`), a Go program
built on [Cobra](https://github.com/spf13/cobra). It wraps the Blaxel Go SDK
(`github.com/blaxel-ai/sdk-go`) and lets users log in, create/deploy agents, MCP
servers, sandboxes, jobs, manage drives, stream logs, and run resources.

Entry point: `main.go` → `cli.Execute` (`cli/root.go`) → `core.Execute`
(`cli/core/root.go`). Requires Go 1.25+.

## Commands (Makefile)

| Task | Command |
|------|---------|
| Dev build (installs `bl`/`blaxel` to `~/.local/bin`) | `make build-dev` |
| Release build (goreleaser) | `make build` |
| Unit tests | `make test` (`go test -count=1 ./...`) |
| Integration tests (needs `BL_API_KEY`, `BL_WORKSPACE`) | `make test-integration` |
| Lint | `make lint` (`golangci-lint run`) |
| Regenerate CLI docs | `make doc` |
| Update the Go SDK | `go get github.com/blaxel-ai/sdk-go@vX.Y.Z && go mod tidy` |

The SDK is not generated from this repo: `blaxel-ai/sdk-go` is generated in
`blaxel-ai/controlplane` (`.stainless/`) and released with release-please. Here
you only ever bump the dependency to a released tag.

Always run `make lint` and `go build ./...` before committing. Integration
tests hit the real platform — never run them against prod data; use a dev
workspace.

## Layout

```
main.go              # binary entry, version/commit ldflags, Sentry init
cli/                 # all command implementations (package cli)
  root.go            # cli.Execute wrapper
  core/              # shared: root command, config, auth, http, registry, doc gen
  register/          # SDK-operation → CLI command bridge
  auth/ chat/ connect/ deploy/ monitor/ server/   # subsystem packages
  *.go               # one file per top-level command (drive.go, get.go, ...)
  *_test.go          # unit tests live next to the code
docs/                # AUTO-GENERATED CLI reference (do not hand-edit; see below)
samples/             # example YAML resource configs
test/                # integration tests + install-script tests
contrib/             # zsh-blaxel-prompt plugin
definition.yml       # OpenAPI-derived spec driving generated SDK operations
```

Keep the root of `cli/` for top-level command files only. Put any other new
code (helpers, shared logic, a new subsystem) in a package inside `cli/`, not
in a new root-level file.

## Command architecture

Each command file registers itself in an `init()` via the registry, then builds
its Cobra tree:

```go
func init() {
    core.RegisterCommand("drive", func() *cobra.Command { return DriveCmd() })
}

func DriveCmd() *cobra.Command {
    cmd := &cobra.Command{ Use: "drive", Short: "...", Long: "...", Example: "..." }
    cmd.AddCommand(DriveListCmd(), DriveGetCmd(), ...)
    return cmd
}
```

To add a command: create `cli/<name>.go`, register it in `init()`, build the
Cobra command, add subcommands, write a `*_test.go`, then run `make doc`.

## CLI documentation generation (important)

The `docs/` directory and the `blaxel-ai/docs` repo's CLI reference pages are
**auto-generated** from this repo by `bl docs` / `make doc`
(`cli/core/doc.go` → `cobra/doc.GenMarkdownTreeCustom`) and synced upstream.
Fix any CLI reference page **here, in the command's source** — edits to the
`docs` repo get overwritten on the next sync.

### Keep help text MDX-safe

Cobra writes a command's `Long` field **verbatim** under `### Synopsis`, with no
code fence. Mintlify renders these pages as MDX, which is strict about HTML/JSX.
Any pre-formatted content in `Long` (or `Short`) must be wrapped in a code fence
in the source, or the docs build breaks:

- Angle-bracket placeholders like `<name>` or `<s>` are parsed as HTML tags.
  `<s>` is a real strikethrough tag and silently breaks everything after it;
  `<name>` is consumed and disappears. This crashes the Mintlify preview build.
- Column alignment built with multiple spaces collapses outside a code block.

Convention (renders correctly in both the terminal `--help` and the docs): wrap
the block in a fence directly in the Go string. See `cli/get.go`
(`bl get mcp-hub` / `sandbox-hub`) and `cli/drive.go`:

```go
Long: `Short prose intro.

` + "```" + `
Pre-formatted listing with <placeholders> and aligned columns
` + "```",
```

`cmd.Example` is already fenced by Cobra, so examples are safe.

After changing any help text, regenerate and inspect before shipping:

```bash
go run . docs -o /tmp/bldocs && cat /tmp/bldocs/bl_<command>.md
```

## Code style

- Go conventions; format with `gofmt`. Run `make lint` before committing.
- Only fix `interface{} → any` (and similar nits) in files you actually changed,
  not pre-existing code in unrelated files.
- Keep tests next to the code as `*_test.go`. Add a unit test for new code paths.

## Agent skills

Repo-local skills live in `.agents/skills/`:
- `build-dev` — `make build-dev`
- `lint` — run `make lint`, fix every error, confirm build passes
