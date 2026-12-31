# gitsync

`git ai` — run it in any repo. It reads your changes, asks a **free OpenRouter model** to group them into logical commits with well-styled messages, lets you review/edit them in a terminal UI, then commits and pushes to the branch you pick.

```
 gitsync  my-app  ·  on main  ·  model qwen/qwen3-coder:free

✓ 5 file(s) in 2 commit(s)
  skipped (not sent, not committed): .env

╭──────────────────────────────────────────────────────────────╮
│ 1/2 feat(auth): add token refresh                            │
│                                                              │
│ - refresh the access token 60s before it expires             │
│ - retry the original request once after refreshing           │
│                                                              │
│ M src/auth.go                                                │
│ A src/refresh.go                                             │
╰──────────────────────────────────────────────────────────────╯
```

## Setup (Windows)

1. Get a free API key at https://openrouter.ai/keys
2. In PowerShell, from this folder:
   ```powershell
   .\install.ps1
   ```
   This (re)builds `gitsync.exe` if Go is installed, creates `config.json` and adds the global alias `git ai`.
3. Put your key in `config.json` → `"api_key"` (or set the `OPENROUTER_API_KEY` environment variable).
   `config.json` is git-ignored so the key never gets committed.

Manual alias, if you prefer:
```
git config --global alias.ai "!'W:/Repos/GitSync/gitsync.exe'"
```

> Use Windows Terminal / PowerShell. In the old Git Bash (mintty) window, interactive TUIs may not receive keys; if that happens run `winpty git ai`, or use Windows Terminal with Git Bash inside it.

## Usage

```
git ai               # review → enter = commit & push to current branch (b = pick another)
git ai --yes         # no interface: commit everything and push the current branch (for scripts and AI agents)
git ai --dry-run     # show what would happen, change nothing
git ai --no-push     # commit on the current branch only
git ai --single      # everything in one commit
git ai --model "qwen/qwen3-coder:free,openrouter/free"   # override models for this run
git ai --config      # show which config file is used
git ai --debug       # save raw model replies to %TEMP%\gitsync-debug.log
```

### AI agents and scripts

`git ai --yes` skips the interface: the model writes the commits, all changes are committed, and the current branch is pushed, **including `main`**. It combines with `--no-push`, `--dry-run`, `--single` and `--model`.

It exits with code 1 and a message on stderr if something goes wrong. If the secret scan finds anything, or HEAD is detached, it stops before sending or committing. It never waits for git to ask for a login, so sign in to your remote once beforehand.

To have an agent use it, add this to the project's `AGENTS.md` or `CLAUDE.md`:

```
To commit and push, run `git ai --yes`. It commits every change in the repo and writes the messages itself.
Do not use `git commit` or `git push`. If it fails, stop and tell me what it said.
```

### Keys

| Screen | Keys |
|---|---|
| Review | `↑/↓` select · `e` edit message · `m` merge into previous commit · `r` regenerate · `h` regenerate with an instruction ("use scope api") · `s` toggle single commit · **`enter` commit & push to the current branch** · `b` pick another branch · `q` cancel |
| Edit | `ctrl+s` save · `esc` discard |
| Branch picker (`b`) | type to filter · `↑/↓` · `enter` select · last row creates a new branch (named after your filter text) · `esc` back |
| Secrets warning | `x` exclude those files · `r` redact values and continue · `q` cancel |

### What happens when you pick a branch

- **Current branch** → commits there, pushes to `origin/<branch>`.
- **Another branch** → `git switch <branch>` first (your uncommitted changes come along; git refuses if they'd conflict, and then nothing is committed), commits there, pushes.
- **New branch** → `git switch -c <name>` from where you are, commits, pushes with upstream set.

Remote branches are refreshed with a background `git fetch` while the model is working.

## Safety

- **Preview first** — nothing is committed until you press enter on the branch picker (or on review with `--no-push`). `--yes` skips this preview.
- **never_send** files (`.env`, keys, certs, `credentials.json`, …) are never sent *and* never committed. `.env.example` is allowed.
- **Secret scan** of every added line (API keys, GitHub/AWS/Stripe/Slack tokens, private keys, JWTs, `password = "..."`, connection strings). If something is found you choose: exclude the file, or redact the values before sending.
- **Diff budget** — lockfiles, minified/generated files, `dist/`, `build/`, binaries are only summarized (name + line counts). Each file's diff is capped (`max_file_chars`) and the whole request too (`max_total_chars`); smallest diffs get priority.
- **Speed** — asks `parallel` models at once and keeps the first good answer; thinking models are told to keep thinking minimal; files are referenced by number so replies stay short. The header shows which model answered and how long it took, so you can put fast ones first in `models`.
- **Fallback models** — tries `models` in order (default `openrouter/free`, OpenRouter's router that picks any available free model). If all fail it looks up the current `:free` models and tries the largest-context ones.
- If a commit fails (e.g. a pre-commit hook), it stops and nothing is pushed. If the push fails, your commits stay local.

## Config (`config.json`)

| Key | Default | Meaning |
|---|---|---|
| `api_key` | — | OpenRouter key (`OPENROUTER_API_KEY` env var overrides) |
| `models` | `["openrouter/free"]` | Tried in order |
| `auto_discover_free_models` | `true` | Fall back to whatever `:free` models exist today |
| `style` | Conventional Commits | Free-text instructions for message style — edit this to personalize |
| `parallel` | `2` | Ask this many models at once; first good answer wins (each counts toward OpenRouter's free daily limit) |
| `reasoning_effort` | `minimal` | How long "thinking" models think: `none`, `minimal`, `low`, `medium`, `high`, `default` |
| `max_commits` | `5` | Max commits the model may split into |
| `max_file_chars` / `max_total_chars` | `6000` / `40000` | Diff size limits |
| `never_send`, `allow_send`, `summarize_only` | see file | Glob patterns; a trailing `/` matches a directory anywhere |
| `remote` | `origin` | Remote to push to |
| `timeout_seconds` | `90` | Per-model request timeout |

Config lookup order: `$GITSYNC_CONFIG` → `config.json` next to `gitsync.exe` → `%AppData%\gitsync\config.json`.

### Style example

```json
"style": "Conventional Commits with a gitmoji after the colon, e.g. \"feat: ✨ add login\". Subject max 60 chars. Body: 2-3 bullets on WHY, not what."
```

## Build

```
go build -o gitsync.exe .
```
Requires Go 1.22+. (The `replace` lines in `go.mod` point `golang.org/x/*` at their official GitHub mirrors; they're harmless and can be removed.)

## Releases

The version lives in `main.go` (`var version = "x.y.z"`). On every push to `main` that touches the code, the **Release** GitHub Action reads that version and, if there is no release `v<version>` yet, builds `gitsync.exe` and publishes a release with:

- `gitsync.exe`
- `gitsync-<version>-windows-amd64.zip` (exe + `install.ps1` + `config.example.json` + README)
- `SHA256SUMS.txt`

Release notes are generated from the commits since the previous release. To ship a new version: bump `version` in `main.go`, commit, push. If the version didn't change, the action does nothing. It can also be started by hand from the Actions tab.

