# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

Upgrading from 0.4.5: back up the database file (`~/.shepherd/shepherd.db`) before you upgrade. The database migrates automatically on startup, and running the migration again changes nothing. Sheep keep their names, providers, models, status and task history. Provider sessions move from sheep to threads: each project's default thread takes over the session of the sheep that ran the project's latest task, so the conversation continues. Each existing project inherits its linked sheep's provider as its `default_provider`, unless it already had one. New projects no longer create a sheep: create sheep first with `shepherd spawn --provider <provider> [--model <model>]` or in **Settings → Sheep**. `shepherd project assign`, `shepherd project unassign` and `POST /api/projects/:name/assign` are gone. Rate-limit handoff now needs a sheep with the target provider: the follow-up waits while those sheep are busy and fails when the provider has no sheep at all.

### Added
- Conversation tabs on the project screen: the Live Output tab now holds one tab per conversation, each with its own output buffer, input, Stop button, running-sheep display and merge-state badge (merged / merge pending / conflict). "New conversation" opens a tab, tabs can be renamed and closed (the server's refusal reason is shown), and closed conversations reopen from a menu. Output lines no longer mix between conversations, the active conversation is kept in the URL (`?thread=`), unread output is marked on background tabs, and the Task History tab gained a conversation column and filter. Issue cards link to their conversation tab
- SSE events carry task and thread identity: `output`, `status_change`, `task_start`, `task_complete`, `task_fail`, `task_stop` and `task_update` include `task_id` and `thread_id` (both omitted when the event belongs to no task, and `thread_id` omitted when the task has no thread, e.g. shepherd review and patrol), while existing fields (`sheep_name`, `project_name`, `text`, `status`, …) keep their names and values. Two new events: `thread_created` (a conversation was created) and `thread_updated` (its title or open/closed state changed), carrying `thread_id`, `project_name` and the new values. The web SSE client listens for both kinds; no screen behavior changes yet
- Conversations (threads) inside a project. Every project task belongs to one thread: the thread named by `thread_id`, else the issue's thread for issue runs, the schedule's thread for scheduled runs, else the project's default thread. Retries, retry-from and handoff follow-ups stay in the original task's thread, and a thread runs one task at a time. New endpoints: `GET`/`POST /api/projects/:name/threads` (list with kind, issue number, status, merge state, last activity, running task and sheep, pending count; create with an optional title), `GET /api/threads/:id` and `PATCH /api/threads/:id` (rename, close, reopen; default and issue threads, and threads with a pending or running task, cannot be closed: 409). `POST /api/tasks` and MCP `task_start` accept `thread_id`, and a closed thread or a thread of another project is refused with 400. Task list and detail responses carry `thread_id`, and `GET /api/tasks` filters by `thread`. CLI: `shepherd queue add --thread <id>` and `shepherd thread list <project>`
- Fetch and pull in the project Git tab, next to push. Fetch refreshes the ahead/behind counters from the remote without touching the working tree. Pull updates the current branch from its upstream: fast-forward by default, and when the branches diverge the screen offers rebase or merge. A conflicted rebase or merge is aborted, so the working tree returns to its pre-pull state and the conflicted files are listed. Pull is refused while a task is running in the same repository; fetch stays allowed
- Merge conflict handling. A thread in `conflict` state appears in the needs-attention list as kind `merge_conflict` (severity 8, action kind `resolve_merge_conflict`, Detail with the thread id and conflicting files; stable fingerprint while one conflict lasts, new on a later conflict) and sends one Discord and Web Push notice when it enters conflict. Three new endpoints resolve it, all 409 while the thread has a running task: `POST /api/threads/:id/resolve` (conflict only) merges the project folder into the worktree with git conflict markers, queues a high-priority resolution task in that worktree (prompt lists the files and asks to keep both intents and verify with build and tests) and moves the thread to `pending`; a successful resolution run merges to `merged`, and another conflict returns it to `conflict` without automatic retry. `POST /api/threads/:id/merge` retries the merge for a `conflict` or `pending` thread after the project folder was fixed by hand. `POST /api/threads/:id/discard` (conflict only, requires `{"confirm": true}`) removes the thread worktree and branch, leaves the project folder and pending tasks alone, and sets `none`. The worktree package gains `SyncWithMarkers`.
- A sheep management screen: `/sheep` and the new Settings → Sheep tab render the same component. It creates sheep with a name (or an auto-assigned one), provider and model, and the list shows each sheep's provider, model, status and the task it is running now (task number and project link). Provider, model and name can be changed in place, LLM name candidates and removal are on every card. `POST /api/sheep` accepts `model`, `PATCH /api/sheep/:name/model` sets or clears it, and `shepherd spawn` accepts `--provider` and `--model`
- Provider and model can be set per project and per issue: `GET /api/projects`, `GET /api/projects/:name` and `PATCH /api/projects/:name` carry `default_provider` and `default_model` (empty means "follow the global setting", an unknown provider is rejected with 400), and issues carry `provider` and `model` through `POST`/`PATCH /api/projects/:name/issues`, MCP `issue_upsert` and the issue detail modal (empty follows the project default)
- Per-project parallelism: `parallelism` on a project (default 1, at most 8). At 1 every task runs in the project folder exactly as before, so upgraded installs keep their behavior. At 2 or more — accepted only when the project folder is a git repository (400 with the reason otherwise) — every task of the project, the default thread included, runs in a per-thread git worktree beside the project folder, started from a snapshot of the folder's current state so uncommitted user changes are included, and synced with the folder before the run. A successful run merges its changes into the project folder automatically and the thread shows `merged`; a merge conflict leaves the folder untouched and the thread shows `conflict` with the conflicting files in `merge_detail`, and a conflicted thread is not dispatched until the conflict is resolved (stage 3). Failed or stopped tasks are not merged: the thread shows `pending` while its worktree holds changes, and so does a thread whose worktree still holds changes after a daemon crash. `GET /api/projects/:name` carries `parallelism`, `parallel_supported` and `parallel_unsupported_reason`; `PATCH /api/projects/:name` accepts `parallelism` and refuses lowering it to 1 while a thread holds unmerged changes (400 with the thread list). Reverting a task that ran in a worktree returns 400 until the checkpoint rework (stage 3)

### Changed
- The queue assigns sheep per task instead of draining each sheep's own queue. A task needs only a project; `POST /api/tasks`, `task_start`, issue execution, schedules and `shepherd queue add` no longer require the project to have a sheep. The processor takes pending tasks by priority, then age, runs at most one task per project, and resolves the task's provider and model from the task, its issue, its project's `default_provider`, or the global `default_provider` (first set wins), then gives it an idle sheep of that provider. It prefers the sheep that ran the previous task of the task's thread. A task whose provider has no sheep fails with `no sheep for provider '<provider>': create a sheep with provider '<provider>'`; sheep of that provider exist but are busy and the task waits. `sheep_name` still pins a task to that sheep, and a pinned task with its own provider runs on that sheep with that provider, so rate-limit handoff follow-ups queued by earlier versions still run. `max_concurrent_tasks` and `concurrency_limits` apply as before
- A task runs in the folder of its own project and uses that project's checkpoint, prompts, rules, MCP servers, wiki and skills, also when the sheep belongs to another project.
- Rate-limit handoff waits and retries when no sheep has the target provider. Follow-up tasks (handoff, context handoff) and retries stay in the task's project and are no longer pinned to the previous sheep
- The response of `POST /api/tasks/:id/retry` no longer has `sheep_name`, because the sheep is chosen when the task runs
- The project screen no longer works through one attached sheep. Its provider and model selectors now edit the project's defaults (`PATCH /api/projects/:name`), with a "follow global default" option; a model choice stored in the browser from earlier versions moves to the server's `default_model` once and the browser copy is deleted. Tasks sent from the screen carry no `sheep_name`, so an idle sheep is assigned per task. The header shows the sheep running the project's current task and its status, or "idle sheep will be auto-assigned" when nothing runs; Stop and prompt injection target the running task and its sheep. When the pool has no sheep for the project's provider, a banner with a link to the sheep management screen appears above the input. The project Settings tab keeps only the MCP server toggles; sheep renaming moved to the sheep management screen
- The project↔sheep one-to-one edge is gone: sheep are a shared pool. On startup the database migrates automatically and repeatably: each linked sheep's provider is copied to its project's empty `default_provider` (a preset value is kept), the legacy `sheep.project_sheep` link is cleared, and every sheep keeps its data. Projects are created without creating, reusing or renaming a sheep, and deleting a project no longer deletes a sheep. Pending tasks left in the queue when the daemon stops are no longer cancelled and run on the next start under the task-based dispatcher
- `GET /api/sheep` no longer returns a `project`; it returns the task each sheep is running (`current_task`) and the dashboard API derives a sheep card's project from that running task. Project responses report the sheep of the project's running or most recent task alongside `default_provider` and `default_model`
- `shepherd flock`, `status`, `log` and `history` show each sheep's provider, model and current task; `shepherd project add` and `shepherd queue add` print first-run guidance when the pool is empty, and `POST /api/projects` and `POST /api/tasks` carry the same guidance as `notice`
- Legacy task-history exports that carry the project on the sheep record (`_type: "sheep"`) still import without error; the task's project is resolved from that sheep and its provider becomes the project's default when empty
- Provider sessions belong to threads instead of sheep. The next task of a thread resumes the thread's session whichever sheep runs it, when `session_reuse` is on and the session was made by the same provider in the same working directory; with another provider or directory the task starts a new session, which then becomes the thread's. Shepherd commands keep their session in one shepherd thread; review and patrol still start fresh. Changing a sheep's provider no longer clears any session, and `shepherd sheep reset --clear-session` / `POST /api/sheep/:name/reset` with `clear_session` clear the session of the thread the sheep ran last. Browser sessions and sheep memory stay per sheep
- On startup an existing database gets its threads automatically and repeatably: each project gets a default thread, each issue with tasks gets a thread titled after the issue, and every existing project task is linked to one of them in a few set-based statements (about 6 s for 100,000 tasks, plus about 8 s for the schema change, once). A project's default thread takes over the session of the sheep that ran its latest task when that sheep worked in no other project afterwards, and the shepherd thread takes over the manager sheep's session, so conversations continue right after the upgrade
- Task history exports carry each task's thread (`thread_id`, `thread_kind`, `thread_title`). Import puts default-thread tasks into the project's default thread and recreates every other exported thread as one chat thread; older exports without threads go to the default thread. Deleting a project deletes its threads

### Removed
- The per-sheep session (`sheep.session_id`): sessions live on threads, see Changed
- `shepherd project assign`, `shepherd project unassign` and `POST /api/projects/:name/assign`: sheep are no longer assigned to projects. Create sheep first with `shepherd spawn --provider <provider> [--model <model>]` or Settings → Sheep; new projects do not create sheep automatically, and existing projects keep their old sheep's provider through the startup migration

## [0.4.5] - 2026-12-17

### Fixed
- A stop could fail with "task #N is owned by another shepherd process", and the row stayed `running`, also after a restart. The owner check accepted any live process that ran a Shepherd binary: a reused PID, a `shepherd mcp` child, an old daemon that was shutting down, or (on Windows) an exited process that another process still held open. Now only the daemon named in the PID file owns a running row. A stop always records the stop; when the running daemon owns the row and the stop comes from another process (for example `shepherd task stop`), the daemon sees the stopped row on its next tick and ends its provider process. On Windows, a process counts as alive only while its exit code is `STILL_ACTIVE`

## [0.4.4] - 2026-12-17

### Fixed
- A stop did not end a running task when no provider process was registered for it: during a rate-limit backoff, during the checkpoint phase, after "Restart server" left an orphaned process, or from `shepherd task stop` in the CLI. The row stayed `running` until a manual database edit. Now a stop marks an orphan row stopped (unless another live Shepherd process owns it), the task checks for stop requests before each run and during the backoff wait, and "Restart server" stops running work, recovers rows, and removes the PID file before the new process starts. Owner checks now also confirm that the PID belongs to a Shepherd binary, so a reused PID no longer blocks recovery

## [0.4.3] - 2026-12-03

### Added
- Start Shepherd with a double click on Windows, macOS, and Linux, or with `shepherd app`. It starts the server, installs the Web UI as an app (PWA) without a browser prompt, opens it in its own window, and adds a menu entry that also starts the server. `shepherd app --remove` undoes it. All existing commands keep their meaning. Releases now have a `Shepherd.app` for macOS, and the Windows binary has an icon
- The login screen creates the first account when none exists, so `shepherd auth setup` is optional. It works only from a browser on the computer that runs Shepherd
- The app shows a page that explains how to start the server while the server is off, and reloads when it is on
- Install button and account login for each provider CLI (Claude, OpenCode, Pi, Grok, Codex, Antigravity) on its settings tab. The tab shows the installed version, the path, and the login state. Install runs the vendor's official installer on the daemon host. Login runs the CLI's own login in a small terminal and shows the login link and one-time code as buttons. On Windows only Codex and Grok can sign in from the Web UI; the others show the command to run
- Two new providers: `codex` (OpenAI Codex CLI) and `antigravity` (Google Antigravity CLI, `agy`). Both work for sheep, rate-limit handoff, the shepherd, sheep naming, and MAGI (`codex_cli`, `antigravity_cli`). Codex tasks get the Shepherd MCP tools automatically; for Antigravity, press Register in Settings → Common → MCP

### Fixed
- After a reboot, a stale PID file that named another program blocked the daemon start, and `serve stop` could kill that program
- The Shepherd MCP server answered notifications such as `notifications/initialized` with an error. JSON-RPC forbids that, and the Antigravity CLI then hid all Shepherd tools from its model
- `claude`, OpenCode and Pi were not found when the vendor's installer put them in a folder outside the daemon's PATH (`~/.local/bin`, `~/.opencode/bin`, `~/.pi/agent/bin`)
- The MCP registration section in Settings → Common showed "Loading..." forever
- A task cancelled after the daemon picked it up was started anyway and recorded as failed. `StartTask` now claims a task only while it is still `pending`, so a cancel that lands first keeps its outcome, and the processor reports the cancel instead of an error
- The retry backoff for a rate-limited sheep could overflow its own delay after many attempts. The doubling loop now stops at the ceiling
- A wiki page heading search read `#` inside a code fence as a heading, so `wiki_edit` in `section` or `line` mode cut the page at the wrong place. Only a `#` outside fences starts a heading now, and `find_replace` keeps the surrounding lines when it reports a match
- The embedded tools kept wrong byte offsets after an edit that met invalid UTF-8, and a `glob` pattern with `**` matched across directories it should not cross. `argInt` now rejects `NaN` and numbers outside the target range instead of passing them on
- The worker's line coalescer and output cap are now linear in the input size, and the cap keeps its truncation marker and a valid UTF-8 tail when a multi-byte character is cut in half

### Changed
- Task list lookups and wiki version lookups now use database indexes instead of a full table scan, so a large task history no longer slows every page load

## [0.4.2] - 2026-11-19

### Added
- The external MCP server's stdio response wait is now a setting: `mcp.stdio_timeout_seconds` (Settings → Embedded → MCP Servers → External MCP Stdio Response Timeout, or by editing the `mcp:` section of `~/.shepherd/embedded.yaml`). It replaces the hard-coded 10 seconds in the JSON-RPC read of every external stdio server (`initialize`, `tools/list`, `tools/call`), and the default is now **600 seconds (10 minutes)** — a slow first call (an `npx` cold start, browser automation, a large tool result) used to fail with "read response timeout" before the server had a chance to answer. Accepts whole seconds (`300`) or a duration (`5m`); the ceiling is 3600 seconds, an invalid value returns 400 from `PUT /api/config/mcp`, and an unusable value in `embedded.yaml` falls back to 600. A save is read-modify-write, so it never clobbers the endpoint list or the magi section. The embedded agent loop's per-tool watchdog now also follows this setting (plus a 30-second margin), so a long MCP call reports its own readable timeout instead of the loop's generic one

## [0.4.1] - 2026-11-18

### Fixed
- An embedded (Copilot-style) or MAGI session called external MCP tools but the model answered "that MCP is not registered in this session". The system prompt listed every tool under one flat `[Available Shepherd MCP Tools]` heading: external tools carried no server name, and `get_*` external tools were filed under Shepherd's own Task management group. The model received the tool definitions but could not tell which servers were connected. Now a new `[Connected External MCP Servers]` section names each ON server with its label, description, and per-server tool list, and lists a failed ON server together with its error. The task log prints one line: `[MCP] external servers for this session: ...`. Duplicate tool names (same as a built-in or another server's tool) are skipped, because the OpenAI-family API rejects duplicate function names. Tool-schema decoding is now tolerant of `type` arrays, `anyOf`, and non-string enums — one bad property used to fail the whole `tools/list` response and drop the server silently; array properties now send `items` and enums are preserved. The post-initialize notification method is corrected to the spec's `notifications/initialized`. A shared `connectProjectExternalMCP` helper replaces the duplicated connection code in the embedded and MAGI paths, and records each server's tool list and connection error

## [0.4.0] - 2026-11-16

### Added
- `deploy/shepherd.system.service` as an optional system-unit example, next to the default user unit
- The shell tool's default run time is now a setting: `bash_timeout` (Settings → Common → Bash Tool Timeout, or `shepherd config set bash_timeout 10m`). It replaces the hard-coded 120 seconds in the `bash`/`shell`/`powershell`/`pwsh` tool, and the default is now **600 seconds (10 minutes)** — a build or test suite that used to be killed at two minutes when the model forgot to pass `timeout` now runs. The per-call `timeout` argument still wins, but it is clamped to 3600 seconds, so a hallucinated value cannot park a turn for days. The tool schema and the timeout message report the effective number instead of a fixed 120, and the agent loop's 5-minute per-tool watchdog now follows this setting (plus a 30-second margin) so it never cuts a legitimate long command short before the shell path can report its own readable timeout. Accepts whole seconds (`300`) or a duration (`5m`); invalid values return 400 from the API and `shepherd config set`, and an unusable value in `config.yaml` falls back to 600
- Upload size is now a setting: `max_upload_mb` (Settings → Common → Max Upload Size, or `shepherd config set max_upload_mb 50`). It replaces the hard-coded 10 MB per-file limit in both upload endpoints (task attachments and the Files tab), and the HTTP body limit is derived from it, so a raised limit works without a rebuild. The daemon re-reads the value on every request — a saved change applies to the next upload, no restart. Range: 1–512 MB (the daemon buffers a whole upload in memory); an invalid value returns 400 and keeps the previous one, and `shepherd config set` validates it too. The browser reads the same number, so its "file too large" message and its image-compression target follow the setting instead of 10 MB. The transport body limit now also clears the 50 MB task-import dump at the default setting, which is what it was before. Behind a reverse proxy or ingress, raise its own body-size limit to match (for example `nginx.ingress.kubernetes.io/proxy-body-size`)

### Fixed
- A Claude task that did nothing and was still recorded as `completed`. Two causes stacked up. (1) The model list for the Claude and manager tabs offered `claude-sonnet-5.5` and `claude-opus-5.5`, which do not exist — every Claude model id uses hyphens — so the CLI printed "There's an issue with the selected model" and exited 1. The list now holds the real ids (`claude-sonnet-5-5`, `claude-opus-5-5`) plus the `fable` alias. (2) That exit was parsed as success: `executeWithStreaming` returned whatever `parseStreamOutput` produced as long as a `result` event existed, but Claude puts a refusal's whole text in that same field, so the presence of a result is not evidence of success. `parseStreamOutput` now reads the terminal event's `is_error`, `api_error_status`, `api_error_type`, and `terminal_reason` into `ExecuteResult`, and both the streaming path and the PTY path (`auto_approve=false`) turn them into an error; `classifyClaudeFailure` prefers those structured fields over raw-output search, and keeps the `rate limit:` prefix a 429 needs for provider handoff (#675). Saving is blocked too: `ValidateClaudeModelID` rejects an id with a dot or a space, and `PATCH /api/config` applies it to `model_claude` and `shepherd_model` (#12082, #884)
- A clean clone could not compile. `internal/server/web_dist` is a `go:embed` directory, and an empty directory with only ignored files makes the embed directive fail with "no matching files found". `web_dist/.gitkeep` is committed again so the embed always has one entry, and `make clean` now preserves it — `rm -rf web_dist` used to reproduce the same failure locally. A guard test asserts the file is still tracked; CI fills the directory before building, so only that test can catch the clone case (#840)
- `install.sh` left a running daemon in place when the PID file was missing, empty, or pointed at a dead or reused pid: it now falls back to `pgrep`, and it checks the command line of a live pid before sending SIGTERM, so a reused pid is never killed by accident. One shared `DAEMON_PATTERN` (`^[^ ]*shepherd (serve|serve-foreground)( |$)`) is used by detection, the stop wait, and `pkill`, so a shell process that merely mentions `shepherd serve` in the middle of its command line is no longer matched (#844)
- In an interactive Claude stream, mid-turn narration was glued onto the next tool header. `parseStreamLine` did not append a newline to discrete text events, so the two arrived on one line and the tool header lost its own line; each discrete event now ends with a newline (#11771)
- The systemd unit runs `serve-foreground` and sets a default `PATH` that includes `~/.local/bin`, so `claude` and `grok` resolve in a user-unit install. Install dir, PATH, and daemon stop/start are now the same across the unit files, `install.sh`, and the READMEs; the READMEs add the mise/asdf/nvm shim case and how to confirm which binary is running
- `CONTRIBUTING.md` stated a source-build order that produced a binary with no Web UI: the Web UI must be built before `go build`, because it is embedded at compile time
- Files-tab upload: `Unexpected token '<', "<html> <h"... is not valid JSON`. A reverse proxy or ingress in front of the daemon refuses a body over its own limit and answers with an HTML error page (nginx writes a 413 page for a body over `proxy-body-size`). The Web UI called `res.json()` on every reply, so that page became a JSON parse error that named neither the limit nor the stage that refused the file. Three layers are fixed: the browser now parses every reply defensively (`web/src/lib/apiResponse.js`) and reports a readable message with the HTTP status; the daemon answers request-level failures — including the oversized-body rejection that fasthttp raises before any handler runs — with the same JSON envelope as its handlers, and a 413 names the current `max_upload_mb` plus the reminder that the proxy enforces its own limit; and the sample ingress manifest raises `proxy-body-size` to 600m, since 50m silently capped every upload no matter what `max_upload_mb` said. The same defensive parsing now covers token refresh and login, where a proxy error page could otherwise be written into the token stores


## [0.3.0] - 2026-11-02

### Added
- PWA icons and favicon redrawn in the Pico Night Gray pixel-art style: night-sky bands, crescent moon, and a lantern staff. `npm run gen:icons` (`web/scripts/gen-icons.mjs`) draws every PNG on integer pixel grids from the sprite in `sprites.js`, with no dependencies beyond `node:zlib`. Adds `apple-touch-icon` (180), a borderless `icon-maskable-512`, and a white `badge-96` notification icon. A `.gitignore` exception (`!web/static/*.png`) fixes icons that were never committed, so CI release builds now ship the favicon and PWA icons

### Changed
- Settings → Shepherd provider list now offers `Embedded` and no longer lists `magi` (which has no single model to select). A manager sheep already saved on `magi` stays in the list; a save that would switch a provider to `magi` returns 400

### Fixed
- `task_complete` / `task_error` now guard the target: a call whose `task_id` differs from the caller's own task is rejected, and a target that is not `pending`/`running` is rejected, so a finished task's summary, error, and `completed_at` are no longer overwritten. The embedded and interactive prompts now inject the current task id in a `[Current Task]` section so the sheep no longer guesses it from `get_status`/`get_history` (#722)
- A stream error whose message says the engine "restarts it on the next request" (Strata `EngineDied`: verify timeout, OOM kill) is now classified as transient and retried, instead of failing the whole task. The retry count stays bounded (at most 6 sends), and the partial answer of a dropped attempt is not kept

## [0.2.0] - 2026-10-30

### Added
- Prebuilt release binaries for Linux, macOS, and Windows (amd64 and arm64), published by the `Release` workflow when a `v*` tag is pushed
- Rate limit handoff: when a task hits a rate limit, a follow-up task continues on the provider and model set in `limit_handoff_provider` / `limit_handoff_model` (selectable in the Claude settings screen) instead of waiting for the backoff retries. When no target is set, the backoff retry behavior does not change
- Task checkpoints: hidden git refs capture the working tree before and after each task, with exact per-file diffs, 3-way revert/undo, API/CLI/web support, configurable retention (`task_checkpoint_retention_days`), and ref cleanup on task deletion
- Skill system: file-based skills with WebUI management, bundled default skills, prompt injection during task execution
- Scheduling system: cron and interval-based task scheduling
- Docs tab in WebUI: project documentation viewer integrated with the server
- Git integration: branch, commit history, and diff viewing in WebUI
- Browser automation: Rod-based browser control with 20+ MCP tools
- MCP server mode for integration with Claude Desktop and other MCP clients
- Multi-provider support: Claude Code, OpenCode, and auto-select
- CONTRIBUTING.md and CHANGELOG.md for open-source readiness
- Direct embedded endpoint `POST /api/embedded/run`: `cd <project> && shepherd` or `shepherd "..."` runs the embedded coding agent in the current directory through the daemon (request-scoped SSE, no project/sheep/queue)
- Task-chat image attachments are compressed in the browser before upload: JPEG quality 90 with the longest side capped at 4096px, then stepwise downscale if a result is still over the server's 10 MB limit. Files that would grow (already-optimized JPEGs, tiny icons) keep their original bytes; the attachment chip shows the before/after sizes

### Changed
- All internal error messages and comments converted to English
- README rewritten in English
- README and README_KO rewritten around the Web UI (shepherd, task changes, MAGI, wiki) with new Pico Night Gray screenshots; the CLI, REST, and full config references were removed
- Internal constants (`ShepherdName`, `ManagerName`) changed from Korean to English
- Documentation IPs and domains replaced with example placeholders
- CLI messages internationalized via i18n package (English and Korean)
- CLI default paths (`shepherd`, `shepherd "..."`, `shepherd task "..."`) are now thin clients for the daemon's embedded agent

### Removed
- Bubbletea TUI (`internal/tui/`) and the `shepherd tui` command
- `charmbracelet/bubbletea`, `bubbles`, and `lipgloss` dependencies

### Security
- JWT secret auto-generated on server startup if not configured
- Empty JWT secret now returns 401 instead of allowing anonymous access
- CORS origin configurable via `SHEPHERD_CORS_ORIGIN` environment variable (no longer hardcoded wildcard)
- Input validation added for git branch names, commit hashes, and file paths
- Build artifacts removed from git tracking

## [0.1.0] - 2025-01-01

### Added
- Initial release
- Shepherd manager: task analysis and routing via Claude Code CLI
- Sheep workers: individual Claude Code instances per project
- Project management: add, remove, assign sheep
- Task queue: pending → running → completed/failed lifecycle
- SQLite database with Ent ORM
- Bubbletea TUI with split-view and real-time streaming
- Web UI: Svelte SPA with SSE real-time updates
- Authentication: JWT + bcrypt, config-based single-user
- Ingress Nginx reverse proxy configuration
- Korean sheep name pool with custom name support
- Graceful shutdown and auto-recovery
