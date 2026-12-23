# Shepherd

A self-hosted control room for a flock of AI coding agents. Sheep are a shared pool of workers, each with its own provider and model; a manager agent (the "shepherd") hands out work, watches it, and reviews the results. You drive all of it from one Web UI.

> 한국어 문서는 [README_KO.md](README_KO.md)를 참고하세요.

![Shepherd dashboard](assets/webui-dashboard.png)

## Highlights

- **A shared sheep pool.** You create sheep and pick each one's provider and model. Every task runs on an idle sheep that fits, and sheep run in parallel with live streamed output.
- **Parallel work per project.** Set a project's parallelism to 2 or more and its conversations run at the same time, each in its own git worktree; successful runs merge back into the project folder automatically and conflicts ask for your decision.
- **A shepherd that manages the flock.** You tell the shepherd what you want. It writes issues, runs them as tasks on the right project, wakes up when the work finishes, and reviews the result.
- **Every change is reversible.** Shepherd snapshots the working tree before and after each task, so you can see exactly what a task changed and revert it.
- **Many AI backends.** Claude Code, OpenCode, Pi, Grok, Codex, and Antigravity CLIs, local or hosted models through the built-in agent, and MAGI, a three-model consensus engine.
- **Project memory.** Each project has an issue tracker and a wiki that the agents read and update.
- **Runs on your machine.** A single Go binary with the Web UI embedded. Installable as a PWA with push notifications.

## The Web UI

### Dashboard

The dashboard shows the whole flock at a glance: which sheep are working or resting, live output from every running task, token usage by project and model (5 hours to 1 year), and recent tasks. You can send extra instructions to a running sheep from its card. The monitor view puts all running tasks side by side.

### Shepherd

The shepherd is a manager agent with no project of its own. It never edits code. It delegates through issues:

1. You give it an instruction in the console.
2. It creates or picks issues and runs them as tasks on the right project, with **watch** turned on.
3. When a watched task finishes, the shepherd wakes up and reviews it. It closes the issue, re-runs it with more guidance, or opens a follow-up issue.
4. A periodic **patrol** checks all projects with plain code (no LLM) and wakes the shepherd only for new problems, such as failed or stuck tasks.

![Shepherd console](assets/webui-shepherd-console.png)

The shepherd screen also has its task history, the patrol log, a **cross-project issue board**, and a **needs-attention** list for things that need your decision. Autonomy tiers (report, plan, execute, full) and daily caps on wakes, active delegations, and cost keep it under control. You set all of this in **Settings → Shepherd**.

![Cross-project issue board](assets/webui-issue-board.png)

![Needs attention](assets/webui-shepherd-attention.png)

### Project workspace

Each project has a workspace with these tabs: **Live Output**, **Task History**, **Files**, **Git**, **Schedules**, **Skills**, **Issues**, **Wiki**, and **Settings**. Live Output opens with a tab for the default conversation and for each conversation with a running or pending task, or with a merge waiting for your decision; each tab has its own output, input box, Stop button, running sheep, and merge-state badge, and you can rename, close or reopen tabs. Every other conversation is in the searchable conversation list, which loads one page at a time; picking one there, opening a `?thread=<id>` link or **New conversation** adds its tab. Every task belongs to exactly one conversation — issue tasks run in the issue's conversation (an issue is one conversation), scheduled tasks in the schedule's conversation, and everything else in the project's default conversation. From Live Output you send tasks, add instructions to a running task, or stop it. The header sets the project's default provider and model ("follow global default" is an option), and shows the sheep running the project's current task. Tasks carry no fixed sheep: an idle sheep of the matching provider runs each one.

![Project live output](assets/webui-project-output.png)

- **Files**: browse and download project files.
- **Git**: commit graph, branches, and diffs. Stage, commit, fetch, pull, and push from the browser. Fetch refreshes the ahead/behind counters from the remote without touching the working tree; pull updates the current branch from its upstream, and when the branches diverge it offers rebase or merge. A conflicted rebase or merge is rolled back to the pre-pull state and lists the conflicted files. Pull is refused while a task is running in the same repository. When the project folder is a plain folder that holds several git repositories, the tab lists them and the graph, branches and changes follow the repository you pick; a folder that is itself a repository behaves exactly as before.
- **Issues**: a small tracker (design, feature, bug). **Execute** turns an issue into a queued task that stays linked to the issue.
- **Schedules**: cron or interval jobs that create tasks automatically.
- **Settings**: per-project options — the Parallelism setting, worktree preparation steps, the worktree list with **Clean now**, and which MCP servers the sheep can use.

### Parallel work

A project runs one task at a time by default. Set its **parallelism** to 2 or more in the project **Settings** tab (Parallelism section, at most 8) or with `PATCH /api/projects/:name` (`{"parallelism": 2}`), and its conversations run at the same time:

![Project settings](assets/webui-project-settings.png)

- Every conversation works in its own git worktree beside the project folder (`<parent>/<project>.worktrees/...` on a `shepherd/` branch). A new worktree starts from a snapshot of the project folder's current state, so uncommitted changes are included, and it is synced with the folder before every run.
- A successful run merges its changes back into the project folder automatically and the conversation shows **merged**. Your HEAD, branches, and index are untouched, and uncommitted changes in the folder survive the merge.
- A merge conflict leaves the project folder untouched and the conversation shows **conflict** with the conflicting files. It appears in the needs-attention list; open its merge status card and choose **Let a sheep resolve**, **Merge now** (after you fixed the folder by hand), or **Discard changes**. A conflicted conversation does not run new tasks until the conflict is resolved.
- A failed or stopped task is not merged: the conversation shows **merge pending** while its worktree holds the changes, until you merge or discard them.

![Merge conflict card](assets/webui-merge-conflict-card.png)

How many conversations actually run at once is the smallest of: the project's parallelism, the number of idle sheep that fit the tasks, the global `max_concurrent_tasks`, and the per-provider `concurrency_limits`.

Things to know:

- **Parallelism needs git 2.40 or newer and a git repository layout.** Parallelism 2 or more is accepted when the `git` in the daemon's `PATH` is 2.40 or newer and the project folder is inside a git repository, or is a plain folder holding git repositories directly inside it (a repository bundle). For a bundle every child repository must pass git's own check and have its own common git directory; otherwise the project stays serial and the reason names the repository, or both folders when they are working trees of the same repository (for example `app` and a linked `app-hotfix` worktree). A child folder with an empty `.git` folder still counts as a repository and fails that check with `not inside a git working tree`. `GET /api/projects/:name` reports a bundle's direct child repository names in `repositories` (an empty list for a single repository or a folder without one) and reports support as `parallel_supported`, with `parallel_unsupported_reason` when it is false; `PATCH /api/projects/:name` refuses parallelism 2 or more with that reason. Other reasons include a folder that is neither layout, git not found, git not answering in time, git refusing the folder (for example "dubious ownership"), or an old git. If a project already has parallelism 2 or more and loses support (all bundle repositories removed, or git starts refusing one), its runs fall back to the project folder and the task output names the reason, with no merge.
- **Repository bundle projects** run each conversation in a bundle folder beside the project folder (`<parent>/<project>.worktrees/<project>/thread-<id>/`): one worktree per repository at the same relative path as in the project folder, so `../api` from `web` reads the same conversation's `api`. A successful run merges all repositories together, all or nothing: if any repository conflicts, no repository in the project folder changes and the conversation shows **conflict** with project-folder paths such as `web/f.txt`. Files outside the repositories (such as `.env` or `docker-compose.yml`) are not copied automatically and never merge; add them with preparation steps, and changes the conversation makes to them are listed in the task output after the merge line. Task changes, per-file diffs, patches, revert, and undo revert work across the repositories with project-folder paths such as `web/f.txt`; revert checks every repository first and changes none when any conflicts. The Parallelism section of the **Settings** tab names the bundled repositories and repeats the outside-file rule. Every task of a bundle spends time on each repository before the run (creating or syncing the worktrees) and after it (merging): measured on Linux with git 2.47, that was 0.3–0.4 s on each side for 3 small repositories and 0.8–1.3 s for 10, and 0.7–1.0 s and 2.2–3.3 s with 2,000 files in every repository (tables in [docs/parallel-worktrees.md](docs/parallel-worktrees.md)). Windows was not measured.
- **Untracked files are not in the worktree** (`.env`, `node_modules`, build caches). Per-project preparation steps fill them in (**Settings** tab, Worktree setup section, or `worktree_setup` in the `PATCH /api/projects/:name` body): `copy` a file or folder, `link` it by symbolic link, or `run` a shell command in the worktree execution folder. The steps run in order before the conversation's first task in a new worktree, and their outputs never merge into the project folder.
- **One conversation's changes are invisible to the others until merged.** The tab's merge badge shows the state.
- **Worktrees are cleaned up automatically.** Closed conversations and finished issue conversations lose their worktree and branch; an open merged conversation keeps its worktree for `worktree_retention_days` (default 7, `0` disables the period rule) after its last activity. The project **Settings** tab lists the worktrees with a **Clean now** button.
- **New conversations also receive the project's recent task history.** Every new task's system prompt carries the project's 3 most recent completed or failed tasks as a `[Recent Task History]` block, so a brand-new conversation can pick up context the project already handled. Conversations are separate, but this block is project-wide. To leave it out, turn off the **Task History** toggle in the Prompt Injection section of **Settings → Common** (config key `include_task_history`, default on).

Ports and databases can collide between concurrent tasks, so the dispatcher gives each running task a slot number and exposes it as an environment variable to the provider process, the shell tool, and the worktree setup commands:

- `SHEPHERD_SLOT` — the task's slot number in its project (always `0` when the project runs one task at a time). Add it to anything that must stay apart: `PORT=$((3000 + SHEPHERD_SLOT)) npm run dev`, `createdb "test_$SHEPHERD_SLOT"`, `docker compose -p "app-$SHEPHERD_SLOT" up -d`.
- `SHEPHERD_TASK_ID` and `SHEPHERD_THREAD_ID` — the queue task and conversation numbers of the run.
- `SHEPHERD_PROJECT_DIR` — the original project folder; `SHEPHERD_WORKTREE` — the worktree folder when the run works in one, empty otherwise.

Tasks of a parallel project also get a short system-prompt notice telling them to add `SHEPHERD_SLOT` to ports and database names.

Preparation step examples (all three were run end to end on real worktrees):

- **Node** (with `node_modules/` and `.env` gitignored, dependencies installed in the project folder): `[{"kind":"copy","path":".env"}, {"kind":"link","path":"node_modules"}, {"kind":"run","command":"npm run build"}]`. A linked `node_modules` serves read-only builds; have tasks install packages inside the worktree instead when they add dependencies.
- **Python**: `[{"kind":"copy","path":".env"}, {"kind":"run","command":"python3 -m venv .venv"}, {"kind":"run","command":".venv/bin/pip install -r requirements.txt"}]`.
- **Go**: `[{"kind":"run","command":"go build -o app ."}]`. Go builds share the machine's build cache, so a warm cache makes this step fast.

### Task changes and revert

The task detail page shows the prompt, the summary, cost and tokens, the full output, and **every file the task changed**, with a diff per file. You can download the changes as a patch or revert the task. The revert uses a 3-way merge, so edits made after the task are kept; it needs git 2.40 or newer. Shepherd stores the snapshots in hidden git refs and does not touch your index, HEAD, or commit history. For a repository bundle project, the changes of every repository are combined with project-folder paths (`api/src/a.go`), each repository keeps its own snapshot refs and commit range, and revert checks every repository before changing any of them (a conflict lists project-folder paths and changes nothing). Reverting before a merge changes the conversation's bundle folder; after a merge it changes the project folder. A task's revert can be undone with **Undo revert**. If a bundle repository folder is gone, the changes view skips a repository whose start and end snapshots have the same tree and HEAD, and names a missing changed repository in `repositories_missing` while the remaining repositories' files still show. Revert skips a missing repository whose start and end trees are the same (even if a commit changed HEAD) and rejects a missing changed repository by name without changing any repository; undo rejects a missing reverted repository the same way. The CLI `task diff` (stderr) and `task detail`, MCP `get_task_detail`, and the manager's review summary report missing repository names; `GET /api/tasks/:id/changes/patch` returns 200 with the remaining repositories' patch, empty when none remain.

![Task changes](assets/webui-task-changes.png)

### MAGI: three models, one answer

MAGI asks three proposers the same question in parallel, each with a different persona (MELCHIOR-1: technical precision, BALTHASAR-2: safety, CASPER-3: practicality). A separate judge compares the answers and writes one synthesis. Low agreement triggers an anonymous debate round. Each proposer can use a different backend, and mixing model families is recommended. MAGI gives advice only: proposers can read files and use the browser, but they cannot edit code.

![MAGI live output](assets/webui-magi-stream.png)

### Wiki

Each project has a markdown wiki for architecture notes, gotchas, and runbooks. Agents read the relevant pages before they start and can add or update pages when they finish, so knowledge carries over between tasks.

![Project wiki](assets/webui-wiki.png)

### More

- **Skills**: reusable prompt templates, global or per project. Agents load the full text only when they need it.
- **Notifications**: PWA Web Push and Discord webhooks for finished and failed tasks and for shepherd reports.
- **Sheep pool**: the `/sheep` screen (also **Settings → Sheep**) creates sheep with a name (or an auto-assigned one), provider and model, and shows each sheep's status and current task. An LLM can suggest names. You can rename sheep, change their provider and model, and remove them at any time.
- **Account**: change the login name and password in **Settings → Common**. Changing them signs out all other sessions.
- **Language**: the Web UI starts in Korean. Switch it to English in **Settings → 공통 → Language** (공통 is the Common tab).

![Sheep pool](assets/webui-sheep-pool.png)

## Providers

Each sheep has one provider and an optional model. You can mix providers in one flock and change a sheep's provider at any time. A task runs on a sheep whose provider matches the task's own setting, its issue's, its project's default, or the global default — first set wins.

| Provider | Backend |
|----------|---------|
| `claude` | Claude Code CLI (default) |
| `opencode` | OpenCode CLI |
| `pi` | Pi coding agent CLI |
| `grok` | Grok CLI |
| `codex` | OpenAI Codex CLI |
| `antigravity` | Google Antigravity CLI (`agy`) |
| `embedded` | Built-in agent loop for any OpenAI-compatible endpoint (llama.cpp, vLLM, Ollama, LM Studio, GitHub Copilot) |
| `magi` | Three-model consensus over the backends above |

The CLI providers use their own login, so Shepherd does not store API keys for them. You add embedded endpoints and configure MAGI in **Settings**.

## Getting started

You need at least one provider (for example the Claude Code CLI in `PATH`, or an OpenAI-compatible endpoint).

Task changes, revert, the Git tab, and parallel work run the `git` found in the daemon's `PATH`. Revert and parallel work need **git 2.40 or newer** (`git --version`).

Prebuilt binaries for Linux, macOS, and Windows are on the [Releases](https://github.com/agurrrrr/shepherd/releases) page. Check a download with `sha256sum -c checksums.txt --ignore-missing` and put the `shepherd` binary in `~/.local/bin` (see [PATH and the install directory](#path-and-the-install-directory)).

To build from source you need **Go 1.25+** and **Node.js 18+**:

```bash
git clone https://github.com/agurrrrr/shepherd.git
cd shepherd
make install            # builds the Web UI and the binary, copies it to ~/.local/bin

shepherd auth setup     # create the Web UI login
shepherd serve -d       # start the daemon
```

### Start with a double click

You do not need a terminal. Double-click the `shepherd` file (`shepherd.exe` on Windows, `Shepherd.app` on macOS). Shepherd then:

1. starts the server if it is not running,
2. installs the Web UI as an app (PWA) and opens it in its own window,
3. adds Shepherd to the app menu. That menu entry also starts the server.

On the first start the window asks you to create an account. Closing the window does not stop the server; use `shepherd serve stop`.

| Command | Result |
|---------|--------|
| `shepherd app` | The same as a double click |
| `shepherd app --remove` | Removes the menu entry and the app's browser profile |

The app needs Chrome, Edge, Brave, Chromium, or Vivaldi. Without one of these, Shepherd opens a tab in your default browser. Keep the file in one place: if you move it, double-click it again to update the menu entry. On Linux, some file managers do not run programs with a double click; run `shepherd app` once and use the menu entry after that. All other commands work as before.

### First project

Open `http://localhost:8585`, sign in, and set up your first project:

1. Open **Settings → Sheep** (or `/sheep`) and create a sheep: pick a name (or leave it to the LLM), a provider, and a model. Sheep are a shared pool; adding a project never creates a sheep.
2. Go to **Projects → Add project** and add your project folder.
3. Open the project and send your first task from **Live Output**. An idle sheep whose provider matches runs it.

The same flow works from the CLI:

```bash
shepherd spawn --provider claude          # create a sheep in the pool
shepherd project add myapp ~/myapp        # register the project folder
shepherd queue add myapp "Add a README"   # queue the first task; an idle sheep runs it
```

Settings are stored in `~/.shepherd/config.yaml`, and the task database is `~/.shepherd/shepherd.db`. You can change almost every option from the **Settings** page. Uploads accept 10 MB per file by default; set a new limit in **Settings → Common → Max Upload Size**. A shell (`bash`) command may run for 10 minutes by default; set a new limit in **Settings → Common → Bash Tool Timeout**. For access from outside your network, put a reverse proxy with HTTPS in front of the daemon, and give that proxy the same body-size limit as the upload setting.

Shepherd also runs as an MCP server (`shepherd mcp`). This gives agents tools for issues, the wiki, task history, skills, and browser automation.

## Run as a service (systemd)

The recommended way to keep the daemon running is a **systemd user unit**. It needs no `sudo`, and it keeps running after logout when lingering is on. The repo ships `deploy/shepherd.service` for this:

```bash
mkdir -p ~/.config/systemd/user
cp deploy/shepherd.service ~/.config/systemd/user/shepherd.service
systemctl --user daemon-reload
systemctl --user enable --now shepherd
loginctl enable-linger $USER   # keep the daemon running after logout (optional)
```

`deploy/shepherd.system.service` is an optional **system** unit. It starts at boot for one named user. Use it only when you want that behavior, and edit `User=` and `PATH` in it first. It needs `sudo`.

Both units run `serve-foreground`, not `serve -d`. Under systemd the process must stay in the foreground so `Restart=` works. `serve -d` forks a detached child, and systemd cannot track that child.

### PATH and the install directory

Set the install directory to `$HOME/.local/bin`, which is where `make install` and `install.sh` install, and put it **first in your PATH**:

```bash
export PATH="$HOME/.local/bin:$PATH"
```

Put it first so your shell and systemd resolve the binary you just installed, instead of an older copy that lives elsewhere (for example a stale `/usr/local/bin/shepherd`). A systemd unit does **not** read your shell login profile, so the unit file itself must also set `PATH` to include `~/.local/bin`. Without that, the daemon cannot find provider CLIs such as `claude` and `grok` installed under `~/.local/bin`, and tasks fail with `exec: "claude": executable file not found in $PATH`. The shipped units already set this PATH.

If you install provider CLIs with a version manager such as mise, asdf, or nvm, the CLI may live in a shim directory (for example `~/.local/share/mise/shims`) instead of `~/.local/bin`. The PATH baked into the shipped units does not include that directory, so the daemon would still fail to find `claude`. Add your shim directory to `Environment=PATH=` in the unit you installed. To check what PATH the running unit actually uses and what your shell resolves, run:

```bash
systemctl --user cat shepherd              # the unit file in effect (check Environment=PATH=)
systemctl --user show-environment          # environment systemd managers pass to services
command -v claude                          # where YOUR shell resolves the CLI (compare with the PATH above)
```

If `command -v claude` points to a directory that is not in the unit's `Environment=PATH=`, add that directory to the unit and run `systemctl --user daemon-reload && systemctl --user restart shepherd` (restart only when no tasks are in progress).

### Confirm which binary is running

Before you restart the daemon after an install, check that the running process is the binary you just built. An old daemon keeps serving even after a new binary is installed.

```bash
shepherd --version                     # version and build time of the binary on PATH
readlink -f "$(command -v shepherd)"   # absolute path of that binary
# For a systemd-managed daemon, see what the unit actually runs:
systemctl --user cat shepherd 2>/dev/null || systemctl cat shepherd
```

If `shepherd --version` shows an old build time, or the resolved path is not `$HOME/.local/bin/shepherd`, a different copy is running. Restart the daemon only when no tasks are in progress. The daemon is the parent of every agent session, so restarting it ends running tasks.

## Upgrading

Stop the daemon before you replace the binary, and start it again afterwards. The database migrates on the first start of a new version.

### From 0.4.5 to 0.5.0

In 0.5.0 sheep are a shared pool instead of one sheep per project. You do not need to create sheep first: the first start of 0.5.0 migrates the database and keeps your sheep.

1. Stop the daemon (`shepherd serve stop`, or `systemctl --user stop shepherd`) and back up the database. Copy every `shepherd.db*` file: 0.4.5 can leave its latest rows in `shepherd.db-wal`, so `shepherd.db` alone may miss the last tasks.

   ```bash
   mkdir -p ~/shepherd-backup-0.4.5
   cp -p ~/.shepherd/shepherd.db* ~/shepherd-backup-0.4.5/
   ```

2. Install 0.5.0 (a release binary, or `make install` from the source) and start the daemon. The first start migrates the database; later starts change nothing. Check `shepherd --version` and `curl -s http://localhost:8585/api/health`; both should report 0.5.0.

What the migration keeps and changes:

- Sheep keep their names, providers, status, and task history, and join the pool. 0.4.5 sheep had no model, so their model is empty; set one in **Settings → Sheep** if you want.
- Each project's default provider becomes the provider of the sheep it was linked to, so its new tasks run on the same kind of sheep as before.
- Each project gets a default conversation that holds its existing tasks and continues the provider session of its latest task.
- Nothing new turns on: parallelism stays 1 and the worktree setup stays empty, so projects work as before.
- `shepherd project assign` and `shepherd project unassign` are gone, because sheep are no longer tied to projects.

To go back to 0.4.5, stop the daemon, delete the current `~/.shepherd/shepherd.db*` files, copy the backup files back, and start 0.4.5. Tasks run after the upgrade are lost. Opening the upgraded database with 0.4.5 instead does start, but no project has a sheep (tasks are refused until you run `shepherd project assign <project> <sheep>` for each project), and 0.4.5 deletes the sheep models and the tasks' merge records. See [CHANGELOG.md](CHANGELOG.md) for the details.

## Development

```bash
go build ./... && go test ./...
cd web && npm install && npm run dev    # Web UI dev server
```

See [CONTRIBUTING.md](CONTRIBUTING.md) and [ARCHITECTURE.md](ARCHITECTURE.md).

## License

MIT. See [LICENSE](LICENSE).

---

> ***"The Lord is my shepherd; I shall not want."*** (Psalm 23:1)
