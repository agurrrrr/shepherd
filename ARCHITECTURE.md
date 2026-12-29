# Architecture

> For Korean version, see [ARCHITECTURE_KO.md](ARCHITECTURE_KO.md).

## Design Principles

1. **All AI interactions go through CLI subprocesses** — no direct API calls, no API key management
2. **Daemon owns all business logic** — CLI, Web UI, and MCP are pure presentation layers
3. **Sheep are a shared pool** — each sheep has a provider and an optional model, and every task runs on an idle sheep that fits
4. **Conversations are the work unit** — every project task belongs to one thread (conversation); a parallel project runs each conversation in its own git worktree and merges successful runs back into the project folder automatically
5. **Single binary deployment** — Web UI is embedded via `go:embed`

## System Overview

```
┌─────────────────────────────────────────────────────────────┐
│                     Shepherd Daemon                          │
│                    (shepherd serve)                           │
│                                                              │
│  ┌──────────┐  ┌───────────┐  ┌──────────┐  ┌───────────┐ │
│  │  Fiber   │  │  Queue    │  │  Auth    │  │ Scheduler │ │
│  │ REST API │  │ Processor │  │ JWT+     │  │ Cron/     │ │
│  │ + SSE    │  │           │  │ bcrypt   │  │ Interval  │ │
│  └────┬─────┘  └─────┬─────┘  └──────────┘  └───────────┘ │
│       │              │                                       │
│  ┌────┴──────────────┴──────┐                               │
│  │       SSE Event Hub       │                               │
│  │  (real-time broadcast)    │                               │
│  └────┬──────────────┬──────┘                               │
│       │              │                                       │
│  ┌────┴────┐   ┌─────┴──────┐   ┌───────────┐             │
│  │ Worker  │   │  SQLite    │   │  Skill    │             │
│  │ Manager │   │ (Ent ORM)  │   │  Engine   │             │
│  └─────────┘   └────────────┘   └───────────┘             │
└──────┬──────────────┬──────────────┬────────────────────────┘
       │              │              │
┌──────┴──┐   ┌──────┴──────┐  ┌───┴────────┐
│  Svelte │   │ Interactive │  │    MCP     │
│  WebUI  │   │  CLI client │  │   Server   │
│(browser)│   │ (terminal)  │  │  (stdio)   │
└─────────┘   └─────────────┘  └────────────┘
```

The queue processor assigns each task with `internal/assign` (provider/model resolution and idle sheep pick). Parallel projects run every conversation in a git worktree managed by `internal/worktree`, which snapshots and merges with `internal/checkpoint`.

## Data Flow

### Task Execution

```
1. Task submitted
   ├── CLI:   shepherd "Add login feature" → POST /api/embedded/run (embedded run in cwd)
   ├── WebUI: POST /api/tasks (project screen) or POST /api/shepherd/tasks (shepherd console)
   ├── MCP:   task_start tool call
   └── Issue execution and schedules create tasks through the same queue

2. Thread decided (internal/queue/thread.go, every path the same way)
   ├── An explicit thread_id joins that thread (closed or foreign-project: refused)
   ├── Issue tasks join the issue's thread; schedule tasks the schedule's thread
   ├── Everything else joins the project's default thread (created on first use)
   └── Retries, retry-from and handoff follow-ups stay in the original thread

3. Queue processor dispatches
   ├── Takes pending tasks by priority, then age
   ├── Resolve provider and model (task → issue → project default →
   │   global default, first set wins; internal/assign)
   ├── Pick an idle sheep of that provider (internal/assign; prefers the
   │   sheep that ran the previous task of the task's thread)
   └── Gate each task: at most one task per thread, at most the project's
       parallelism per project, a conflicted thread is not dispatched,
       and max_concurrent_tasks / concurrency_limits apply

4. Worktree prepared (parallelism 2+ projects only; internal/queue/worktree.go)
   ├── New conversation: the worktree is created from a snapshot of the
   │   project folder (uncommitted changes included), then the project's
   │   worktree_setup steps run in it
   └── Existing worktree: Sync with the project folder; a sync conflict puts
       the thread into conflict and the run does not start

5. Worker executes
   ├── In the conversation's worktree (parallel projects) or the project
   │   folder (parallelism 1), with SHEPHERD_SLOT and the other identity
   │   variables (see Task Environment Variables)
   ├── Claude Code CLI: claude --print --resume <session_id> -p <prompt>
   ├── Or OpenCode CLI: opencode --resume <session_id> -p <prompt>
   └── Output is streamed in real-time via SSE (task_id and thread_id on
       every task event)

6. Results recorded
   ├── Checkpoint snapshots at start and end refs; parallel runs snapshot the
   │   worktree, serial runs the project folder
   ├── Task status: running → completed/failed; summary, modified files, error
   └── Session ID stored on the task's thread for conversation continuity

7. Merge (parallelism 2+ projects only; internal/worktree Merge)
   ├── Success: a 3-way merge-tree of the worktree into the project folder's
   │   snapshot, applied to the folder (HEAD, branches and index untouched);
   │   the thread shows merged and merge-pre/merge-post refs are recorded
   ├── Conflict: the folder stays untouched, the thread shows conflict with
   │   the file list and raises a needs-attention item; the user resolves it
   │   with resolve / merge / discard (see Threads)
   └── Failed or stopped: no merge; the thread shows pending while its
       worktree holds the changes
```

### Assignment Rules (`internal/assign`)

`internal/assign` holds the pure rules both the queue processor and other
callers share. It imports only the standard library.

**Provider and model resolution** (`Resolve`) checks four levels in order —
task, issue, project default, global default — and takes the provider from
the first level that sets one. The model is then taken from that same level
or a higher one; models below the provider's level are ignored because they
may belong to a different provider.

**Stored preferences** (`Pref.Apply`): a project, an issue and a sheep store a
provider and a model, and a model means something only to the provider it was
chosen for. Every writer passes a change through `Pref.Apply`, so the two stay
together: a change to another provider drops the model unless the same change
names one, and a model stored where no provider is set takes the provider that
level follows at that moment (the project default, then the global default).
`auto` and `claude` count as one provider. A retry does not copy the model of
the failed run unless the task itself names the provider; it is assigned again
from these levels. On the first start after this rule, `db.RepairStoredModels`
clears embedded endpoint IDs left under another provider and gives models
without a provider the one they follow; `PRAGMA user_version` makes it run once
per database.

**Sheep pick** (`Pick`):

- A task pinned to a sheep (`sheep_name`) has only that sheep as a candidate:
  missing → `PinnedMissing`, busy → `PinnedBusy`, idle but wrong provider →
  `NoSheepForProvider`. Pick never falls back to another sheep.
- Unpinned tasks choose among idle sheep whose provider matches. When the
  task names a model, a candidate sheep must have the same model or an empty
  model (a generalist).
- Ties break by the caller's hint (the sheep that ran the project's previous
  task), then exact model match, then longest idle, then name.
- If no sheep of the provider exists at all, the task fails with a reason
  naming the provider. If sheep of that provider exist but are busy, the task
  waits.

### Direct Embedded Run (CLI)

`shepherd` and `shepherd "..."` take a shortcut that skips steps 2–3 above: the
CLI sends `{project_path: cwd, prompt}` to `POST /api/embedded/run`. The daemon
runs its already-wired embedded executor in that directory and streams the
output back as request-scoped SSE (never through the global `/api/events` hub).
No project registration, sheep assignment, or queue task is involved.

### Authentication Flow

```
POST /api/auth/login {username, password}
  → bcrypt verify against config hash
  → Issue JWT access token (24h) + refresh token (7d)
  → Client stores tokens, sends Bearer header on each request

AuthMiddleware:
  → Extract Bearer token from Authorization header
  → Verify JWT signature and expiration
  → Reject if JWT secret is empty (security: no anonymous fallback)
```

## Package Architecture

```
cmd/shepherd/
└── main.go              # CLI entrypoint (~2000 lines)
                         # All Cobra commands defined here

ent/
└── schema/              # Database entities
    ├── sheep.go         # id, name, status, provider, model
    ├── thread.go        # id, title, kind, status, session (id, provider, dir), merge_state, project_id
    ├── project.go       # id, name, path, description, default_provider, default_model
    ├── task.go          # id, prompt, status, summary, files_modified, error
    ├── skill.go         # id, name, content, tags, project_id (nullable)
    └── schedule.go      # id, type, expression, prompt, enabled, project_id

internal/
├── agent/               # AI provider abstraction
│   ├── provider.go      # AgentProvider interface
│   ├── claude.go        # Claude Code CLI wrapper
│   ├── opencode.go      # OpenCode CLI wrapper
│   └── router.go        # Auto-select logic based on prompt analysis
│
├── assign/              # Pure provider/model resolution and idle sheep pick
│   └── assign.go        # Resolve, Pick, Pref.Apply, Requirement, Choice
│
├── browser/             # Browser automation (Rod)
│   ├── manager.go       # Browser lifecycle (launch, connect, close)
│   ├── session.go       # Per-sheep session management, multi-page
│   └── actions.go       # 20+ actions (click, type, screenshot, etc.)
│
├── checkpoint/          # Working-tree snapshots via hidden git refs
│   ├── checkpoint.go    # Probe, Take, Changes, Transplant, task refs
│   └── gitversion.go    # CheckGitVersion (git 2.40 or newer for MergeTree)
│
├── config/              # Viper-based YAML configuration
│   └── config.go        # Defaults, load, get/set, file path
│
├── daemon/              # Daemon process management
│   └── daemon.go        # PID file, signal handling, start/stop/status
│
├── db/                  # SQLite database
│   └── db.go            # Ent client initialization
│
├── i18n/                # Internationalization
│   └── i18n.go          # Messages struct with ko/en, T() accessor
│
├── manager/             # Task analysis & routing
│   └── manager.go       # Claude CLI-based intent analysis with JSON schema
│
├── mcp/                 # MCP server (JSON-RPC 2.0 over stdio)
│   └── server.go        # Tool registration, request handling
│
├── names/               # Sheep name management
│   └── names.go         # Default pool + custom names CRUD
│
├── project/             # Project management
│   └── project.go       # Add, remove, list, default provider/model
│
├── queue/               # Task lifecycle
│   ├── queue.go         # Create, process, complete, fail, list
│   ├── processor.go     # Dispatch loop: idle-sheep pick, concurrency limits, checkpoints, rate-limit retries
│   ├── thread.go        # Which thread a task joins (default/issue/schedule/session) and thread change events
│   ├── worktree.go      # Per-thread merge state machine (none/pending/merged/conflict), sync and merge after runs
│   ├── conflict.go      # Conflict resolution: conflicting file list, priority resolve task, resolve merge
│   └── worktree_prune.go # Retention-based cleanup of thread worktrees and orphan shepherd branches
│
├── scheduler/           # Scheduled task execution
│   └── scheduler.go     # Cron parser, interval timer, auto-task creation
│
├── server/              # HTTP server (Fiber)
│   ├── server.go        # App init, route registration, middleware
│   ├── auth.go          # JWT issue/verify, bcrypt, login/refresh
│   ├── middleware.go     # Auth middleware, CORS
│   ├── sse.go           # SSE Event Hub (broadcast to all clients)
│   ├── handlers_sheep.go
│   ├── handlers_project.go
│   ├── handlers_task.go
│   ├── handlers_system.go
│   ├── handlers_git.go       # Read-only git operations
│   ├── handlers_docs.go      # Project markdown viewer
│   ├── handlers_skill.go
│   ├── handlers_schedule.go
│   └── handlers_upload.go
│
├── skill/               # Skill system
│   └── skill.go         # CRUD, bundled skills, import/export
│
├── worker/              # Sheep execution
│   ├── worker.go        # CRUD, status management
│   └── interactive.go   # CLI subprocess execution, output parsing
│
└── worktree/            # Per-thread git worktrees below a manager root
    ├── worktree.go      # Manager, Ensure, List, Remove, Supported
    ├── cleanup.go       # ManagerForProject, Branches, orphan change checks
    └── merge.go         # Merge, Sync, Result

web/                     # Svelte SPA (JavaScript only, no TypeScript)
├── src/
│   ├── lib/
│   │   ├── api.js       # REST client with auto Bearer token
│   │   ├── sse.js       # SSE connection with auto-reconnect
│   │   └── stores.js    # Svelte stores (auth, sheep, tasks, etc.)
│   └── routes/          # SvelteKit file-based routing
│       ├── +page.svelte           # Dashboard
│       ├── login/+page.svelte     # Login
│       ├── sheep/+page.svelte     # Sheep management
│       ├── projects/+page.svelte  # Project list
│       ├── projects/[name]/       # Project detail (git, docs, schedules)
│       ├── tasks/+page.svelte     # Task list
│       ├── tasks/[id]/            # Task detail
│       ├── schedules/+page.svelte # Schedule management
│       ├── skills/+page.svelte    # Skill management
│       └── settings/+page.svelte  # Settings
└── build/               # Production build → embedded via go:embed
```

## Realtime Events (SSE)

`GET /api/events` streams every daemon event to all subscribers (`internal/server/sse.go`; broadcast is not filtered per subscriber). The queue processor reports task events through small event structs (`internal/queue/processor.go`), the server turns them into payloads (`WireProcessorCallbacks` in `internal/server/server.go`), and thread creation and changes reach subscribers through the queue's thread hooks (`WireThreadEventCallbacks`).

Every payload keeps the legacy fields — `sheep_name`, `project_name` — with their old names and meanings, and adds the identity of the task and its thread:

| Event | When | Extra fields |
|---|---|---|
| `output` | one output line of a running task | `task_id`, `thread_id`, `text` |
| `task_start` | the task begins running | `task_id`, `thread_id`, `prompt` |
| `task_complete` | the task completed | `task_id`, `thread_id`, `summary` |
| `task_fail` | the task failed (including a recovered panic) | `task_id`, `thread_id`, `error` |
| `task_stop` | the task stopped (user stop, question) | `task_id`, `thread_id`, `reason` |
| `task_update` | a task's revert state changed | `task_id`, `thread_id`, `reverted_at` |
| `status_change` | a sheep's status changed | `status`; `task_id`, `thread_id` when a task caused it |
| `thread_created` | a thread was created (task resolution, thread API, first use) | `thread_id`, `project_name`, `title`, `kind`, `status` |
| `thread_updated` | a thread's title or open/closed state changed | `thread_id`, `project_name`, `title`, `status` |

Identity rules:

- `task_id` and `thread_id` are omitted when zero: a shepherd task without a thread omits `thread_id`, and a `status_change` no task caused (the error→idle auto-heal) omits both.
- `thread_updated` fires for title, open/closed and merge-state changes; its payload carries `thread_id`, `project_name`, `title` and `status`, so clients refresh the merge state from the thread list.
- The project-less `shepherd` thread never emits thread events — it is internal session storage.
- The other event kinds (`provider_change`, `sheep_renamed`, `schedule_*`, `skill_*`) are unchanged.

## Task Checkpoints

`internal/checkpoint` snapshots a project's working tree with git plumbing only. It imports `internal/procutil` and the standard library, never `ent`, `queue`, or `server`, so the queue and API can share it without an import cycle.

- **Refs**: `refs/shepherd/tasks/<id>/start`, `end`, `pre-revert`, `reverted`, `merge-pre`, `merge-post`. Only this prefix is listed or deleted, so a caller bug cannot touch user branches or tags.
- **Temporary index**: each snapshot copies the real index (preserving mtime) to `shepherd-ckpt-index-<random>` under the common git dir and runs `git add -A` with `GIT_INDEX_FILE`. The user's real index is never modified, and the temporary index plus its lock file are removed on both success and failure. Repositories without commits get a parentless snapshot commit.
- **Files called `nul` on Windows**: Git for Windows can neither add nor delete a file called `nul`, and Git Bash makes one for `cmd 2>nul` or when it hands `/dev/null` as an argument to a Node program. The embedded shell tool and the `run` setup steps point such redirections at `/dev/null` (`rewriteNulRedirects` in `internal/embedded`), on Windows the prompt of every provider with a shell carries a short notice, and `worktree.RemoveNulFiles` deletes the ones a run still wrote, before its end snapshot. When an older `nul` makes `git add -A` fail, the snapshot leaves it out and tries once more.
- **Size limits**: 20,000 untracked files, 50 MB per file, 200 MB total. Oversized trees return `ErrTooLarge` and create no ref. Dropping only the large files would make the start and end snapshots cover different sets and produce fake additions/deletions.
- **Diff and restore**: diffs always use `--no-color --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/` so user git config cannot break parsing. Restores use `git merge-tree --write-tree --merge-base` for a 3-way merge and `git apply` (no `--index`) so the user's index stays untouched. `--merge-base` first shipped in git 2.40, so `MergeTree` answers an older git with "git 2.40 or newer is required (found …)" (`CheckGitVersion`). Conflicts return the file list and leave the working tree unchanged.
- **Worktree runs**: a task of a parallelism 2+ project checkpoints inside its conversation worktree, while the snapshot commits and refs live in the repository's common git dir. When the worktree was removed, the change view reads the snapshots from the project folder; paths keep the same repository-relative prefix for subdirectory projects. A parallelism-1 task checkpoints in the project folder as before. A repository bundle (parallelism 1 in the project folder or 2+ in the conversation's bundle folder) snapshots every repository into the same task ref names in each repository; `Classify` supplies the repository list, and the task row stores per-repository commits in `repository_snapshots` while the legacy single-repository columns stay empty and unchanged. A repository snapshot failure is all-or-nothing for the bundle, names the repository in `checkpoint_error` and the log line, and leaves no partial refs; when two bundle repositories are working trees of the same repository the checkpoint is skipped with both folder names in `checkpoint_error` and the log instead of overwriting shared task refs; a repository added during the run is not included in that task's snapshots, and a repository removed before the end snapshot fails the end snapshot naming it. `repository_snapshots` also keeps each repository's start and end tree and HEAD. When a repository folder is gone or is a broken linked worktree, the change view skips it if its start and end trees and HEADs match and otherwise shows the remaining repositories' files with its name in `repositories_missing`; a snapshot record without tree metadata is treated as missing. The CLI `task diff` (on stderr), `task detail`, MCP `get_task_detail`, and the manager's review summary all report `repositories_missing`. `GET /api/tasks/:id/changes` merges the repositories' files with project-folder paths (`api/src/a.go`) and adds `repositories` (name, start, end, head_start, head_end, commits_during_task) only for bundles; each repository's patch is prefixed so the combined patch applies at the project folder. `GET /api/tasks/:id/changes/patch` returns 200 with the remaining repositories' patch (empty when none remain), and the missing names are in `repositories_missing` of `/changes`.
- **Merge record**: when a successful worktree run's merge applies changes to the project folder, the processor records the project folder's pre and post merge snapshots at `merge-pre` and `merge-post` and saves `merged_at`, `merge_pre`, `merge_post` on the task. For a bundle merge it stores each repository's Pre/Post snapshot from `Result.Repositories` in `repository_snapshots` and records the merge refs in each project repository. Task responses expose `merged_at`; task detail also carries the two snapshot SHAs for single repositories. If loading the task row fails with an error other than NotFound, the merge record is not saved, so existing `repository_snapshots` are not overwritten with only the merge entries.
- **Revert rules**: a parallelism-1 task reverts in the project folder as before. A merged worktree task reverts in the project folder with the 3-way `Transplant` (other conversations' merged changes and the user's uncommitted edits survive; conflicts list the files and change nothing), and the next task's `Sync` brings the worktree back in line. An unmerged worktree task (thread `pending` or `conflict`) reverts only its conversation worktree and never touches the project folder; if that worktree was already removed it fails with a clear error. Undo follows the same target rule. For a bundle the same target rule selects the project folder or the bundle folder; every repository is locked in name order, each repository's patch is built and checked with `git apply --check` before any is applied, and a conflict returns project-folder paths and changes no repository. After applying, each changed repository's pre-revert and reverted snapshots are saved in `repository_snapshots` and in its task refs; an apply I/O error names the applied repositories and keeps their saved records, and undo reverses them all-or-nothing. A bundle revert skips a missing repository whose start and end trees are the same (its HEAD may differ when the task only committed existing working-tree changes), and rejects a missing changed repository by name without touching any repository; undo rejects a missing reverted repository the same way.
- **Running checks**: reverting the project folder refuses while a task runs directly in that folder (parallelism 1) or a worktree merge into it is in progress, but ignores tasks running in other conversations' worktrees. Reverting a worktree refuses only while a task of the same conversation is running. For a bundle project folder a direct run in the same bundle folder or a running task sharing any of its repositories also blocks the revert.
- **Process safety**: `Take` and `Transplant` serialize by the common git directory (`CommonGitDir`) with a process-local mutex shared with `internal/worktree`. All git invocations run with `LC_ALL=C`, because merge-tree conflict text is parsed. Author and committer are fixed to `shepherd <shepherd@localhost>`.
- **Retention**: `task_checkpoint_retention_days` (default 30, `0` disables) drives a pruner that runs once after daemon startup and then daily. It groups all task refs (including merge refs) by task ID, deletes refs for tasks missing from the DB or older than the cutoff (`completed_at`, or `reverted_at` after a revert), and logs `[checkpoint] pruned N refs in <dir>`. A deleted worktree task is pruned through its project folder. A bundle task's repositories are collected from `repository_snapshots` under its checkpoint and project folders. Snapshot objects are left to git's default gc (unreachable after two weeks). Deleting a task removes its refs first; a failure there is logged and retried by the pruner.
- **Known limits**: for parallelism-1 tasks, changes made by other processes during a task are included in its snapshot, because the snapshot is the whole project working tree. Worktree runs snapshot an isolated worktree, so other processes' changes are not included. If the daemon dies mid-task there is no end snapshot, and the recovered task records `checkpoint_error` instead of a silent partial diff. Export/import carries checkpoint metadata but not the refs, so a restore elsewhere has no diff history.
- **Task deletion**: `queue.DeleteTask` deletes all of a task's checkpoint refs (including merge refs) before removing the row, falling back to the project folder when the worktree was removed; for a bundle it deletes them from every repository in `repository_snapshots`. The failure is logged and does not block deletion.

## Threads

A thread is one conversation of a project (`ent/schema/thread.go`). Every project task belongs to exactly one thread; shepherd tasks have none.

- **Which thread**: `internal/queue/thread.go` decides it when the task is created, the same way for every path (API, MCP, CLI, issues, schedules, retries). An explicit `thread_id` joins that thread and is refused when the thread is closed or in another project. An issue task joins the issue's thread, a schedule task the schedule's thread, any other task the project's default thread; each is created on first use. Retries, retry-from and handoff follow-ups stay in the original task's thread.
- **One task at a time**: a thread runs one task at a time, and a project runs at most its parallelism tasks at once (default 1). A conflicted thread is not dispatched until the conflict is resolved. The processor prefers the sheep that ran the thread's previous task.
- **Session**: the provider session lives on the thread, not on the sheep. A run resumes it when `session_reuse` is on, the run is not forced fresh, and the session was made by the same provider in the same working directory (`docs/parallel-worktrees.md` A); otherwise it starts fresh. When the run ends, its session replaces the thread's. The shepherd's commands keep their session in the one project-less `shepherd` thread; review and patrol runs always start fresh.
- **Listing**: `GET /api/projects/:name/threads` answers in three shapes. No parameters returns every thread (CLI, worktree cleanup, the Task History filter). `view=active&include=<ids>` returns the tab row the project screen opens with: the default thread, threads with a running or pending task, threads whose merge is pending or conflict, and the included ids. `limit`/`page`/`q` returns one page of all threads, most recently active first. A thread's last activity is its newest task's latest of `created_at`, `started_at` and `completed_at`, read from the covering index `task_dashboard` so task output is never read.
- **Closing**: chat and schedule threads can be closed when no task is pending or running; default, issue and shepherd threads stay open. A schedule's next run reopens its thread.
- **Merge conflicts**: when a thread's worktree merge or sync conflicts, the thread enters `merge_state=conflict` with the conflicting files in `merge_detail` and its queued tasks wait. It appears in the needs-attention list as kind `merge_conflict` (severity 8, action kind `resolve_merge_conflict`, Detail carries `thread_id` and `conflict_files`; the fingerprint uses the thread's updated_at so it stays stable during one conflict and changes on a new one). Entering conflict sends one Discord and Web Push notice. Three actions resolve it, all refused with 409 while the thread has a running task: `POST /api/threads/:id/resolve` (allowed only in conflict) merges the project folder into the worktree with conflict markers via `worktree.SyncWithMarkers`, queues a priority resolution task in that worktree with the file list and build/test instructions, and moves the thread to `pending`; the normal merge on task success then moves it to `merged`, or back to `conflict` on another conflict with no automatic retry. `POST /api/threads/:id/merge` (conflict or pending) retries the worktree merge and records `merged`, `none`, or `conflict`. `POST /api/threads/:id/discard` (conflict only, body `{"confirm": true}`) removes the thread worktree and branch without touching the project folder and sets `none`; pending tasks are kept and the next one starts from a fresh worktree.
- **Upgrade**: on startup `db.MigrateThreads` gives every project a default thread, every issue with tasks its thread, and links existing tasks. The default thread takes over the session of the sheep that ran the project's latest task, unless that sheep worked in another project afterwards, so the conversation continues after the upgrade. It runs in one transaction and repeats without effect.

## Worktrees

`internal/worktree` gives each conversation (thread) one git worktree below a caller-supplied `Manager.Root`. It imports `internal/checkpoint` and the standard library only, never `ent`, `queue`, or `server`.

- **Support check**: `Supported` reports whether a project's conversations can run in worktrees: the project folder is inside a git working tree (`checkpoint.Probe`), or is a repository bundle whose every direct child repository passes `checkpoint.Probe` and has its own common git directory, and git is 2.40 or newer (`checkpoint.CheckGitVersion`). Its reason tells apart a folder that is not a repository, a bundle repository that failed the probe (naming that repository), two child folders that are working trees of the same repository (naming both folders), a missing git executable, a git that did not answer within the 30-second limit, a git refusal such as "dubious ownership", a folder inside a git directory or a bare repository, and an old git. `GET /api/projects/:name` returns `parallel_supported` and `parallel_unsupported_reason`, adds `repositories` (the bundle's sorted child repository names; an empty list for a single repository or a folder without one), and `PATCH` refuses parallelism 2 or more with the reason. The project settings screen reads `repositories` to show a notice in its Parallelism section for a supported bundle: the repository count and names, and the rule that files outside the repositories are neither brought into the conversation folder nor merged. A run of a project that lost support falls back to the project folder and reports why without merging, and cleanup paths for an unsupported folder skip their worktree steps. A passing version check is remembered for the life of the process, so only a failing one runs `git --version` again.
- **Location**: a worktree lives at `<Root>/<Project>/<Key>` on branch `shepherd/<Key>`. Per `docs/parallel-worktrees.md`, callers put `Root` beside the project folder (`<parent>/<project>.worktrees`) and fall back to a config-directory path: read and cleanup paths use the beside-project folder only when it exists and never create it, and adding a missing worktree creates that folder and falls back when the parent is not writable. It must never be inside the project working tree. The worktree is always the full repository, while `WorkDir` is the worktree top level plus the project's subfolder prefix when the project is a subfolder.
- **Start point**: `Ensure` creates a new worktree from `StartPoint`, a snapshot commit (so uncommitted changes are included and repositories without commits work), and records that commit as the baseline ref `refs/shepherd/worktrees/<Key>/base`. An existing worktree for the same key is reused unchanged and ignores `StartPoint`. If the branch still exists after its folder was deleted, stale metadata is pruned, the branch is moved to the recorded baseline ref when there is one, and the worktree is recreated from it, so changes already merged into the project folder are not reverted by the next `Merge`; unmerged commits on the branch are discarded with the missing folder. Without a baseline ref the worktree is recreated from the branch. `Worktree.Recreated` reports the recreation, the task output includes `🌳 worktree folder was missing; recreated from the last merged state`, and a thread in `pending` or `conflict` merge state returns to `none` because its unmerged worktree changes are gone.
- **Repository bundles**: `Classify` is the single source for the project layout: `ProjectSingleRepository`, `ProjectRepositoryBundle` (direct child folders that are git working-tree tops with `.git` as a folder or regular file; hidden folders, symlinks, `node_modules` and `<name>.worktrees` skipped; repository names must be safe as a path segment and git ref, with Korean names and internal spaces allowed), or `ProjectNotRepository` with a one-line reason. A bundle's worktrees live at `<Root>/<Project>/<Key>/<repo>` with the run folder at `<Root>/<Project>/<Key>`, branch `shepherd/<Key>`, and the baseline ref in each repository. `Ensure` snapshots each repository itself (uncommitted changes included; `StartPoint` applies only to a single repository), reuses existing worktrees, adds repositories created later, and completes a partly created bundle on the next call; a repository removed from the project folder is left untouched. `Find` requires every repository, `List` returns one item per bundle, `Dirty` is true when any repository is dirty, `Branches` is the sorted union, and `Remove` removes every repository's worktree, optional branch and baseline, and the bundle folder itself; any dirty repository or remaining bundle-folder content requires `Force`. Repositories are locked in name order. `Supported` returns true for a bundle when git is new enough, every current repository passes `checkpoint.Probe`, and no two child folders share a common git directory (working trees of the same repository), naming a repository that fails or both folders that share one.
- **Bundle dispatcher integration**: a bundle project with parallelism 2 or more runs each task in its thread's bundle folder (`SHEPHERD_WORKTREE` is `<Root>/<Project>/<Key>`, `SHEPHERD_PROJECT_DIR` the project folder). A missing bundle is created from each repository's own snapshot, an existing one is synced, a sync conflict moves the thread to `conflict` without running, and a resolution task uses `SyncWithMarkers` with project-folder paths in its prompt (matching the bundle run folder). `session_dir` is the bundle folder so a thread's next task reuses the bundle and session. Task checkpoints snapshot each repository (see Task Checkpoints). A successful run merges all repositories all-or-nothing, prints `🔀 merged N file(s) in M repositories into the project folder` (`in 1 repository` when M is 1), then reports `OutsideChanges` as `🔀 N file(s) outside the repositories were not merged: …` (with `(scan truncated)` when truncated); a conflict leaves every project repository unchanged and stores project-folder paths such as `web/f.txt` in `merge_detail`. Failed/stopped dirty bundles become `pending` before the task's terminal status, recovery uses the same pending path, and resolve/merge/discard, cleanup (thread and project delete, prune, worktree list, lowering parallelism blocked by pending or conflict threads), and the support-lost fallback (project folder, reason in output, no merge) use the bundle-aware manager. Old worktrees of another layout are not reported by the new layout's `List` or removed by its cleanup; a bundle-to-single path collision fails with `ErrPathOccupied` without overwriting the old bundle folder, and a single-to-bundle run creates repository worktrees inside the old single worktree folder, whose other files appear in `OutsideChanges` and are reported but not merged. Task changes, diffs, patches, revert, and undo revert support bundles (see Task Checkpoints). Repositories are handled one after another, so the time a bundle adds before the run (create or sync, start snapshots) and after it (end snapshots, merge) grows with the repository count: measured through the daemon with small repositories, 0.28–0.42 s before and 0.31–0.40 s after for 3 repositories, and 0.81–1.28 s and 0.93–1.27 s for 10 (tables in `docs/parallel-worktrees.md`).
- **Removal**: `Remove` refuses a dirty or untracked worktree with `ErrDirtyWorktree` unless `Force` is set; removing a missing worktree succeeds. `DeleteBranch` deletes only `shepherd/<Key>` (when no worktree has it checked out) and the baseline ref. When git reports a file it could not delete (Git for Windows and a file called `nul`), it has already dropped the worktree, so `Remove` deletes the rest of the folder itself.
- **Merge and Sync**: `Merge` follows Method A in `docs/parallel-worktrees.md`: it snapshots the project folder and the worktree (`Pre`/`Post` are project-folder snapshots), runs `git merge-tree --write-tree` with the recorded baseline as merge base, and applies the result with `git apply` (no `--index`). Project HEAD, branches, and the user's index are untouched; uncommitted and staged user changes survive, and agent commits are flattened into working-tree changes. On success the baseline moves to the worktree snapshot so the next `Merge` is `UpToDate`. `Sync` does the same in the other direction (project snapshot as theirs, keeping unmerged worktree changes) and moves the baseline to the project snapshot. A conflict returns `State Conflict` with the file list, leaves both folders unchanged, and does not move the baseline. `SyncWithMarkers` does the same sync merge but applies the conflicted result with git conflict markers in the worktree (never touching the project folder) and moves the baseline to the project snapshot, so an agent can resolve the markers in place and a later `Merge` carries only the resolution. `DryRun` reports `Merged`, `UpToDate`, or `Conflict` without changing folders or refs.
- **Bundle Merge and Sync**: for a repository bundle `Merge`, `Sync`, and `SyncWithMarkers` keep the single-repository API and states. `Merge` snapshots every project repository and its bundle worktree, resolves each repository's baseline ref, and checks every changed repository with `merge-tree` and `git apply --check` before touching anything; a repository whose worktree tree equals its baseline is skipped. Any conflict returns `State Conflict` with project-folder paths (`web/f.txt`), applies nothing and moves no baseline; when all are clean, only changed repositories are applied and their baselines move. `Result.Repositories` holds per-repository `Pre`/`Post` snapshots in name order while `Result.Pre`/`Post` stay empty; single-repository results are unchanged. `Sync` performs the all-or-nothing check in reverse and adds a repository that appeared in the project folder from its project snapshot (not on `Conflict` or `DryRun`); if a repository's bundle worktree folder is missing while its branch exists, `Sync` and `SyncWithMarkers` return `ErrWorktreeNotFound` instead of recreating it (callers run `Ensure`). `SyncWithMarkers` writes markers into conflicting repositories, brings clean project changes into the rest, applies every repository's patch before moving any baseline (so a failed apply leaves every baseline unchanged and a retry still reports the conflicts), and then advances every repository's baseline to its project snapshot so a resolved `Merge` finishes cleanly. `DryRun` changes no folder or ref. Repositories are locked in name order. If applying fails after some repositories were applied, the error names the applied and not-applied repositories (`applied: api; not applied: docs, web`), only the applied repositories' baselines moved, and the failed call also returns `Result.Repositories` with the snapshots collected so far; calling `Merge` again applies the rest without repeating the earlier change. Known limits: a failed repository's partial working-tree change is not rolled back, a repository removed from the project folder is ignored by `Merge` and `HasUnmergedChanges`, a failed post snapshot leaves that applied repository's `Post` empty, `Merge` requires every current repository to already have a worktree (a new repository is added by `Ensure` or `Sync`), and files outside repositories are not merged.
- **Safety**: keys with path separators, `..`, whitespace, or characters git refs cannot hold are rejected; project names must be single path segments. Only paths below `Root`, branches below `shepherd/`, and refs below `refs/shepherd/` are created, moved, listed, or deleted, so user worktrees, branches, and refs never appear in `List` and cannot be removed. `List` returns only managed worktrees. The git tab's commit graph and branch list leave out `refs/shepherd/*`, the `shepherd/` branches, and the HEADs of linked worktrees (`git log --single-worktree --all`), so conversation worktrees do not show up as user history.
- **Cleanup and retention**: `internal/queue/worktree_prune.go` holds the cleanup rule table and runs with the checkpoint pruner's schedule (once shortly after startup, then daily). A closed thread whose `merge_state` is `none` or `merged`, and an issue thread whose issue is `done` with `merge_state` `merged`, lose both worktree and `shepherd/` branch immediately. An open thread with `merge_state` `merged` keeps its worktree for `worktree_retention_days` (default 7; 0 disables only this period rule) after its last activity, then loses only the worktree: the branch is pointed at the baseline and the baseline ref stays, so the next task's `Ensure` recreates the worktree from the merged state. Threads with a running or pending task, and threads in `pending` or `conflict` merge state, are never removed automatically. Orphan worktrees below `Root` with no thread and orphan `shepherd/` branches are removed only when they hold no changes relative to their baseline; otherwise the path is logged and kept. Each project logs `[worktree] removed N worktrees in <project>`. A failed removal (for example a locked folder on Windows) is logged and the rest of the pass continues, so the next cycle retries it. User worktrees and branches outside `Root`/`shepherd/` are never touched. Sessions resume in a recreated same-path worktree where the provider supports it (`docs/parallel-worktrees.md` A); otherwise the executor starts a new session.
- **Thread and project deletion**: `DELETE /api/threads/:id` deletes only a closed non-default thread and removes its worktree and `shepherd/` branch; pending/conflict or unmerged work requires `force=true` (409 otherwise), and task history is kept by clearing the tasks' thread link in the same transaction. `DELETE /api/projects/:name` removes the project's worktrees and `shepherd/` branches too and needs `force=true` (`shepherd project remove --force`) when any thread still has unmerged changes; it also clears the deleted threads' task links so history survives. `GET /api/projects/:name/worktrees` lists each existing thread worktree's path, size, last activity and merge state; `POST /api/projects/:name/worktrees/prune` runs the same rules for one project (the project settings screen's list and "Clean now" button).
- **Concurrency**: `Ensure`, `List`, `Remove`, `Merge`, and `Sync` serialize per repository by the common git directory (`git rev-parse --git-common-dir`), the same process-local lock used by `checkpoint.Take` and `checkpoint.Transplant`, so worktrees of the same repository share one lock. Git runs with the same `LC_ALL=C` environment as checkpoints.
- **Known limits**: `git apply --check` runs before applying, so a conflict or patch-check failure leaves both folders untouched. An I/O failure during `git apply`, or a failure while taking the post snapshot or moving the baseline ref, is not rolled back and can leave the destination partially applied or the baseline stale. For a bundle, applied repositories keep their moved baselines and the failed repository may need inspection; calling `Merge` again applies only the remaining repositories. The lock is process-local, so external processes editing the same working tree are not excluded. Submodules, symlinks, binary files, huge trees, and empty-repository merges were not measured (see `docs/parallel-worktrees.md`).

## Task Environment Variables

A run exposes its identity to the processes it spawns (#25). `envutil.ShepherdTaskEnv` is the single source of the variables; the provider child processes (`worker.applyTaskEnv`), the `shepherd mcp` stdio child config (`GetMCPConfigJSON`, `codexArgs`), the embedded shell tool (`ExecuteOptions.TaskEnv`), and the worktree setup run steps (`worktree.SetupOptions`) all carry the same set:

| Variable | Value | Omitted when |
|---|---|---|
| `SHEPHERD_SLOT` | The task's per-project slot number | never — always present, `0` when the project runs one task at a time |
| `SHEPHERD_TASK_ID` | Queue task number | the run does not belong to a queue task |
| `SHEPHERD_THREAD_ID` | Conversation (thread) number | the task has no thread |
| `SHEPHERD_PROJECT_DIR` | The original project folder | the run has no project |
| `SHEPHERD_WORKTREE` | The worktree folder of the run | the run does not work in a worktree |

Slots come from the dispatcher's `slotAllocator` (`internal/queue`): `executeTask` acquires the smallest number no running task of the project holds and releases it when the run ends, so two tasks dispatched in the same tick get different numbers and a finished number is reusable. The map is memory-only on purpose — a daemon restart runs `RecoverStuckTasks`, which marks every running task failed, so the fresh empty map matches the empty running set. Tasks of a project with parallelism 2 or more also get a short system-prompt notice (`parallelRunSection`) telling them to add `SHEPHERD_SLOT` to ports and database names; single-task projects keep the prompt unchanged.

## Entity Relationships

```
Sheep pool               # Sheep are not tied to projects; tasks pick idle sheep
Project 1:N Task         # A project has many tasks
Sheep 1:N Task           # A sheep executes many tasks (one at a time)
Project 1:N Schedule     # A project has many schedules
Project 1:N Thread       # A project has many conversations (threads)
Thread 1:N Task          # Every project task belongs to one thread
Issue 0:1 Thread         # An issue's tasks share one thread
Schedule 0:1 Thread      # A schedule's tasks share one thread
Project 0:N Skill        # A project can have project-scoped skills
(global) 0:N Skill       # Skills with no project_id are global
```

## Key Technical Decisions

| Decision | Rationale |
|----------|-----------|
| CLI subprocess for AI | No API key management; Claude Code handles auth |
| SQLite + Ent ORM | Type-safe, auto-generated, no external DB dependency |
| Fiber HTTP framework | Fast, Express-like API, built-in middleware |
| SSE over WebSockets | Simpler, HTTP-native, sufficient for one-way streaming |
| Svelte (JS only) | Lightweight, no TypeScript complexity |
| go:embed for WebUI | Single binary deployment, no separate static server |
| Direct embedded endpoint | CLI `shepherd "..."` runs the agent in cwd via `/api/embedded/run`, bypassing manager/sheep/queue |
| Rod for browser | Chromium DevTools Protocol, no external browser driver |
| Config-based auth | Single-user tool; no need for user table in DB |
| Sheep pool, per-task assignment | Provider and model are chosen per task (task → issue → project → global); sheep stay reusable across projects |
| Sessions on threads | A conversation continues whichever sheep runs its next task. Browser sessions and sheep memory stay per sheep: a sheep runs one task at a time, so nothing shares them concurrently |
| Auto-merge on success, ask only on conflict | Parallel conversations must land in one folder without manual steps; a conflict is the one case where a wrong guess costs, so it stops and asks (resolve / merge / discard) |
| One task per sheep | Sheep state, the circuit breaker, live output and browser profiles all assume one sheep = one run; more parallelism means more sheep, not more slots per sheep |
| Non-git projects stay serial | Worktrees need a git repository and git 2.40 or newer; parallelism is pinned to 1 and the settings screen shows the reason |
| Conversation as the work unit | Issues are conversations (retries and review rounds reuse the worktree and branch), and free "new conversations" open beside them; sessions live on the thread, not the sheep |

Considered and rejected:

- **Several sheep running in the same folder at once**: files, build artifacts, and checkpoints interleave, and because a checkpoint snapshots the whole folder, revert stops being exact.
- **Copying the whole folder per task**: works without git, but it is heavy and there is no sound way to combine the results back.
- **Several execution slots per sheep**: sheep state, the circuit breaker, streamed output, and browser profiles are built on "one sheep, one run".

## Multi-Provider Architecture

```
AgentProvider (interface)
├── ClaudeProvider    # claude --print --output-format json
├── OpenCodeProvider  # opencode -p <prompt> --resume <session>
└── AutoRouter        # Analyzes prompt → selects best provider
                      # Falls back on rate limit
```

Each sheep carries a provider and an optional model; how a task's provider
and model are resolved, see Assignment Rules (`internal/assign`) above.

## Security Model

- **Authentication**: JWT + bcrypt, single-user config-based
- **JWT auto-generation**: 32-byte random secret on first start
- **Empty JWT rejection**: Returns 401 (no anonymous fallback)
- **CORS**: Configurable via `SHEPHERD_CORS_ORIGIN` env var
- **Git input validation**: Branch names, commit hashes, file paths sanitized
- **Path traversal protection**: Docs endpoint restricts to `.md` files within project
- **No secrets in repo**: Config file in `~/.shepherd/`, not in project directory
- **Worktree setup commands**: `run` steps in a project's `worktree_setup` execute shell commands with the daemon user's privileges in the conversation worktree. They can only be changed through the authenticated `PATCH /api/projects/:name` settings API; no MCP/agent tool can modify project settings, so an agent cannot add or change a preparation command. `copy`/`link` paths are restricted to relative paths inside the project folder (no `..`, absolute paths, `.git`, or symlink escapes)
