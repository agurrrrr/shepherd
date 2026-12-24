# Parallel worktrees: session, start-point, merge and untracked-file measurements

> **This is a pre-implementation measurement record.** It was written for the
> design review before the parallel-worktree code landed. The final behaviour
> is documented in `README.md` (Parallel work) and `ARCHITECTURE.md` (Threads
> and Worktrees); the measurement text below is unchanged and describes the
> probe environment, not the shipped code. How the recommendations turned out:
>
> - **Merge Method A was implemented** as recommended: `internal/worktree`
>   `Merge`/`Sync` use `merge-tree --write-tree` plus patch apply, leave the
>   project HEAD, branches and index untouched, and serialize per repository.
> - **The worktree root beside the project folder was implemented** with the
>   config-directory fallback the document recommends.
> - **Fixed per-conversation worktree paths were implemented**: a thread owns
>   its worktree, and a conversation whose run directory changed starts a
>   fresh session, as recommended (the session resumes only within the same
>   provider and directory).
> - **Added after the measurement, not covered here**: per-project preparation
>   steps (`worktree_setup` copy/link/run), the per-task `SHEPHERD_SLOT` and
>   identity environment variables, worktree retention and cleanup, and the
>   merge-conflict resolution actions.
> - **git 2.40 is the minimum for merges, found after release**: the probes
>   ran on git 2.47.3 only. `merge-tree --merge-base` does not exist before
>   2.40 (with git 2.39.5 every `Merge` and `Sync` failed with `unknown
>   option`), so parallelism is now refused on an older git.
> - The measurement limits below still stand (Windows not measured, some
>   providers not installed, submodules and large trees not measured).

This document records the measurements behind stage 2 of the parallel-worktree
design (issue shepherd#4). Baseline commit: `c01dfa5` (v0.4.5, 2026-12-17).
No Go or Web code is changed by this document; the scripts below are probes
run in temporary directories and were not added to the repository.

The assumptions and cost questions checked here were:

- **A.** Provider sessions are tied to the working directory, so a session kept
  on a thread can be resumed from another worktree.
- **B.** The snapshot commit produced by `checkpoint.Take` (working tree,
  including uncommitted changes) can be the start commit of a worktree.
- **C.** The `git merge-tree --write-tree` + patch-apply approach used by
  `checkpoint.Transplant` can also be used to merge a finished thread back into
  the project folder.
- **D.** What untracked and ignored files cost when they are missing from a
  new worktree.

## Measurement environment

| Item | Version / note |
|---|---|
| OS | Linux x86_64 (all measurements; Windows was not measured) |
| git | 2.47.3 |
| Claude Code CLI | 2.1.329 |
| OpenCode CLI | 1.19.6 |
| Go | 1.25.0 (toolchain used for the build-cache benchmark) |
| Node / npm | v20.19.2 / 9.2.0 |
| Pi, Grok, Codex, Antigravity | **not measured** — binaries are not installed in the probe environment |
| npm registry | default public registry reachable (used only for `npm ci` of one tiny fixture package) |

All temporary paths below are written as `<tmp>`. The probe helper and the
reproduction scripts are in the [Appendix](#appendix-reproduction-scripts).
The scripts were run twice (once for the numbers here, once again end to end
from these scripts). Hashes and commit times differ between runs; exit codes,
file lists, status output and conflict lists were identical.

---

## A. Provider sessions and working directory

### A1–A2. Claude Code: session storage and resume from another worktree

Claude Code in the probe environment is installed but its OAuth session is
expired. Creating a session still writes the session file, so session lookup
and storage could be measured, but the API call fails before the model answers:

```text
$ claude -p --session-id <uuid> --model haiku "My secret word is PINEAPPLE. Reply OK."
Failed to authenticate: OAuth session expired and could not be refreshed
(exit 1)
```

Commands run (full script: `session-claude.sh`, Appendix):

```bash
# X = project folder, Y = another git worktree of the same repository
claude -p --session-id "$SID" --model haiku "My secret word is PINEAPPLE. Reply OK."   # in X
claude --resume "$SID"        -p --model haiku "What is my secret word?"               # in X and in Y
claude --resume 00000000-0000-0000-0000-000000000000 -p --model haiku "hi"             # in Y
git worktree remove "$Y" && git worktree add -b wt2 "$Y" HEAD                          # recreate same path
claude --resume "$SID"        -p --model haiku "What is my secret word?"               # in recreated Y
claude --continue             -p --model haiku "hi"                                     # in a fresh worktree
```

Output, abridged (paths are generic; the CLI prints the error on stdout):

| Step | Output | Exit | What changed on disk |
|---|---|---|---|
| create in X | `Failed to authenticate: OAuth session expired and could not be refreshed` | 1 | `~/.claude/projects/<encoded-X>/<sid>.jsonl` created (37,089 bytes) |
| resume nonexistent id in Y | `No conversation found with session ID: 00000000-0000-0000-0000-000000000000` | 1 | no file change |
| resume existing id in Y | `Failed to authenticate: OAuth session expired and could not be refreshed` | 1 | the **original** X session file grew to 42,132 bytes, no session file was created under Y |
| delete + recreate Y at the same path, resume existing id | `Failed to authenticate: OAuth session expired and could not be refreshed` | 1 | the same X session file grew to 45,366 bytes |
| `--continue` in a fresh worktree Y2 | `Failed to authenticate: OAuth session expired and could not be refreshed` | 1 | a new session file/project dir for Y2 was created; it did not pick X's session |

Session storage observed:

- Location: `~/.claude/projects/<encoded-cwd>/<session-id>.jsonl`. In the tested
  paths, `/` was replaced by `-` (for example, `<tmp>/A5Claude/repo` became
  `-tmp-...-A5Claude-repo`). Exact escaping of characters other than `/` was
  not tested.
- One JSONL file per session. Each record carries `type`, `sessionId`, `cwd`,
  `gitBranch`, `version`, and message fields; `type` values observed included
  `queue-operation`, `user`, `attachment`, `assistant`, `last-prompt`,
  `cost-state`. `~/.claude/sessions/` was empty after each run.
- After resuming the X session from Y, the new records were appended to the
  file under the **X** project directory, but their `cwd` field was **Y**:
  `cwds = [<tmp>/.../repo, <tmp>/.../wt]`.
- `--resume <session-id>` finds an existing session from another directory (the
  nonexistent-id run failed with `No conversation found`, while the existing-id
  run reached authentication); `--continue` is directory-local and started a
  fresh session in a fresh worktree.

**Conclusion for Claude Code:** session *lookup and storage* are not restricted
to the starting directory: resuming by ID from another worktree or from a
recreated worktree resolves the session, and the original session file remains
in the directory-keyed project folder. **Not measured:** whether the model
actually recalls earlier content, and which directory tools run in on resume.
Both require a completed API turn; authentication is expired and we did not
locate, alter or bypass credentials. The recall question must be re-measured
once the CLI is logged in.

### A3. OpenCode: measured recall across folders and recreated worktree

OpenCode 1.19.6 is installed. `opencode providers list` printed `0 credentials`,
yet `opencode run` completed with the built-in `opencode` / `big-pickle`
provider (observed in the CLI log), so the session behavior could be measured
end to end. No credential files were read.

Fixture: repository X (`<tmp>/.../repo`) and worktree Y (`<tmp>/.../wt`) of the
same repository. Commands (full script: `session-opencode.sh`, Appendix):

```bash
cd "$Y"
opencode run --format json "Remember the codeword BLUEBERRY. Reply with READY only."
opencode run --format json -s "$SID" "What is the codeword? Reply with one word."  # in Y
# delete Y and re-add a worktree at the same path, then:
opencode run --format json -s "$SID" "What is the codeword? Reply with one word."  # in recreated Y
opencode run --format json -s "$SID" "What is the codeword? Reply with one word."  # in X (different cwd)
```

Results (session `ses_...`; text is the assistant's final text part both on
stdout and in the SQLite `part` table):

| Step | Result | Elapsed / exit |
|---|---|---|
| create in Y (`BLUEBERRY`) | stdout text `READY` | ~6.9 s, rc 0 |
| resume in Y (same path) | stdout text `BLUEBERRY` | ~6.8 s, rc 0 |
| delete Y, recreate Y at the same path, resume | stdout text `BLUEBERRY` | ~7.6 s, rc 0 |
| resume Y's session in X (different cwd) | **stdout empty; CLI did not exit**; DB `part` still received text `BLUEBERRY` | `timeout` rc 124 after 45 s |
| resume Y's session in an unrelated repo Z (earlier run) | DB received `BLUEBERRY`; CLI did not exit | `timeout` rc 124 after 25 s |
| create in X (`CRANBERRY`), resume X's session in Y (earlier run) | DB received `CRANBERRY`; CLI did not exit | `timeout` rc 124 after 25 s |

The same-directory and recreated-same-path runs exited normally and printed the
answer. Every **cross-directory** resume produced the answer in the database
but the process hung without writing stdout (killed by `timeout`). A 20 s timeout
in one run caught the assistant record before its text part was stored; 45 s
was sufficient for the answer, but the process still did not exit.

Storage and keys observed in `~/.local/share/opencode/opencode.db` (SQLite):

- `session.directory` is the exact working directory at session creation; the
  thread session in Y had `<tmp>/.../wt`, the one in X had `<tmp>/.../repo`.
- `session.workspace_id` was `NULL`; `project.worktree` was the worktree path.
- Both worktree Y and main folder X shared one `project_id`; `project_directory`
  had rows for both directories, with `strategy='git_worktree'` for the
  linked worktree and `NULL` for the main checkout.
- Messages and text parts are stored in the shared SQLite database
  (`message`, `part` tables), keyed by `session_id`; there are no per-directory
  session files.

**Conclusion for OpenCode:** the conversation is global by session ID and
recalls earlier content from another worktree, and from a worktree recreated at
the same path. However, resuming from a different directory hangs the CLI after
the answer is produced (1.19.6), so an automated worker that waits for stdout
and process exit cannot use cross-directory resume. Same-path resume and
recreated-same-path resume work normally.

### A3 (continued). Other providers

Pi, Grok, Codex and Antigravity are **not measured**: their binaries are not
installed in the probe environment (`command -v` found only `claude` and
`opencode`). No attempts were made to install or log into them.

### A4. Recommendation for a conversation whose folder changes

1. **Pin one stable working directory per thread (conversation).** The thread
   stores the worktree path; retries and review rounds reuse that exact path.
   Do not rename or move a live thread's worktree.
2. **Recreating a worktree at the same path keeps both providers' sessions
   usable.** Claude resolves the ID from any path (recall unverified); OpenCode
   resumes normally after same-path recreate. Recreating at a *different* path
   is not equivalent for OpenCode (cross-directory hang) and is unverified for
   Claude recall.
3. **When the project's parallel count changes from 1 to 2 (or back), do not
   silently resume the same session in the new directory.** The in-progress
   conversation's directory changes from the project folder to a worktree (or
   vice versa). Recommended behavior on the next task of an existing thread:
   create/reuse the thread's worktree, then **start a new provider session**
   (clear the thread's `session_id`, omit `--resume`/`-s`) and record/notify
   that the session was restarted because the working directory changed. This
   avoids relying on cross-directory recall (Claude, unmeasured) and the
   OpenCode cross-directory CLI hang. A fresh session is also the simplest
   deterministic behavior for existing threads when switching 2 -> 1.
4. Use `--resume <session-id>` / `-s <session-id>` for normal continuation,
   not `--continue` (Claude `--continue` was directory-local and created a new
   session in a fresh worktree).
5. This does not overturn the four confirmed decisions or the parent design;
   it reinforces "session ID belongs to the thread" and adds the rule "a thread
   never changes its execution directory without starting a new session".

---

## B. Start point: snapshot commit as worktree start

Helper: `$TMPDIR/probe` (source in Appendix) calls the real
`checkpoint.Take`, `checkpoint.Transplant` and `checkpoint.Probe` functions.

### B1. Tracked modification, new file, ignored files

Script (`b.sh`, section B1):

```bash
cd "$ROOT/b1" && git init -q
printf 'v1\n' > tracked.txt; printf '.env\nnode_modules/\n' > .gitignore
git add tracked.txt .gitignore && git commit -qm base
printf 'v2\n' > tracked.txt          # tracked modification
printf 'new\n' > newfile.txt         # untracked, not ignored
printf 'SECRET=1\n' > .env           # ignored
mkdir -p node_modules/pkg && printf 'module.exports=1\n' > node_modules/pkg/index.js  # ignored
SNAP=$($TMPDIR/probe take "$ROOT/b1" refs/shepherd/tasks/1/start)
SHA=$(echo "$SNAP" | python3 -c 'import json,sys;print(json.load(sys.stdin)["commit"])')
git worktree add -q -b task/1 "$ROOT/b1-wt" "$SHA"
```

Output core:

```text
take={"commit":"<sha>","head":"<HEAD-sha>","tree":"<tree-sha>"}
snapshot files: .gitignore newfile.txt tracked.txt
worktree add rc=0
wt files: .git .gitignore newfile.txt tracked.txt
tracked=v2 newfile=present dotenv=absent node_modules=absent
wt status: []
project status: [ M tracked.txt;?? newfile.txt;]
snapshot parent == HEAD (same sha)
```

**Conclusion:** `checkpoint.Take` creates a snapshot commit whose parent is the
current HEAD and whose tree contains tracked modifications and non-ignored
untracked files, while `.env` and `node_modules/` (ignored) are absent. The
snapshot SHA works directly in `git worktree add -b <branch> <path> <sha>`;
the new worktree is clean and contains exactly the snapshot tree. The original
project's HEAD and index were untouched (status still ` M` / `??`). **B is
confirmed.**

### B2. Edge cases

#### No commits (and empty repository)

```bash
git init -q "$ROOT/b2a"; printf 'hello\n' > "$ROOT/b2a/a.txt"
SNAP=$($TMPDIR/probe take "$ROOT/b2a" refs/shepherd/tasks/1/start)
# snapshot has no parent: parents=[<sha>]; tree has a.txt
git worktree add -q -b task/1 "$ROOT/b2a-wt" "$SHA"   # rc=0; a.txt = hello
# truly empty repo: take produces commit with empty tree (4b825dc...); worktree add rc=0
```

**Conclusion:** a repository without commits works: `Take` returns `head:""`
and a root commit (no parent); `git worktree add` from it works. A truly empty
repository produces a commit with the empty tree and also works as a worktree
start. (`git init` default branch and no-commit merge behavior were not tested
beyond worktree creation.)

#### Project path is a subfolder of the repository

Repository top has `sub/f.txt` and `other/g.txt` committed at `v1`. Both are
modified (`sub/f.txt=sub-v2`, `other/g.txt=other-v2`), and both get a new
untracked file (`sub/new.txt`, `other/new.txt`). Then:

```bash
$TMPDIR/probe probe "$ROOT/b2b/sub"
# {"top":"<tmp>/.../b2b","prefix":"sub","err":""}
SNAP=$($TMPDIR/probe take "$ROOT/b2b/sub" refs/shepherd/tasks/1/start)
```

Output core:

```text
snapshot: other/g.txt sub/f.txt sub/new.txt
sub/f=sub-v2 other/g=other-v1
worktree root=[.git other sub]
wt/sub/f=sub-v2 wt/other/g=other-v1 sub/new=present other/new=missing
```

**Conclusion:** `Probe` reports `top=<repo>` and `prefix=sub`. `Take(dir=sub)`
stages changes only under `.` (the subfolder): uncommitted changes outside the
prefix (`other/g.txt=other-v2`, `other/new.txt`) are **not** included; the
snapshot keeps `other/g.txt` at HEAD (`v1`). The resulting worktree is the full
repository (`other` and `sub`), and the execution directory for the project
must be `<worktree>/sub` (with `prefix` applied). The snapshot is still a
complete commit usable by `git worktree add`. General worktree code should
therefore create the worktree at repository top and run tasks in
`<worktree>/<prefix>`.

#### Nested repositories and submodules

| Case | Snapshot tree | Worktree after `git worktree add` |
|---|---|---|
| nested git repo with commits (`nested/n.txt`) | `160000 commit <nested-HEAD> nested` + `root.txt` | directory `nested/` exists, empty |
| nested git repo with no commits | `root.txt` only (nested directory excluded) | no `nested/` |
| both a committed nested repo and an empty nested repo at repo root | `root.txt` only — **both** excluded | neither present |
| git submodule `sm` with committed gitlink and an uncommitted change inside `sm/s.txt` | `160000 commit <recorded-sha> sm` (uncommitted change inside submodule not captured; parent status showed ` M s.txt`) | `sm/` empty; `git submodule status` = `-<sha> sm` (not initialized) |

**Conclusion:** nested repositories are stored only as gitlinks when they have
a commit; a nested repo without commits is excluded (and if that triggers the
retry in `checkpoint.Take`, other nested repos in the same snapshot are also
excluded). Submodules are recorded only at the committed gitlink SHA;
uncommitted submodule content is not in the snapshot. Neither is populated by
`git worktree add`; a preparation command is required if a task needs them.
Nested repos/submodules were **not** tested in the merge scenarios (C).

### B3. Concurrent snapshots from two worktrees

`$TMPDIR/probe concurrent` starts two goroutines **in one process** that call
`checkpoint.Take` on two different worktrees at the same time (this directly
exercises `lockRepo(top)`, whose key is the worktree top path and therefore
does not serialize two worktrees in the same process).

```bash
# two worktrees b3-w1 and b3-w2 with different edits
for i in $(seq 1 10); do
  $TMPDIR/probe concurrent "$ROOT/b3-w1" refs/shepherd/tasks/1/start \
                                  "$ROOT/b3-w2" refs/shepherd/tasks/2/start
done
# same ref from both worktrees, 10 runs:
$TMPDIR/probe concurrent "$ROOT/b3-w1" refs/shepherd/tasks/9/start \
                        "$ROOT/b3-w2" refs/shepherd/tasks/9/start
```

Output core:

```text
distinct refs: 10/10 passed   (errs == ["",""])
same ref:      10/10 passed
leftover temp indexes: []     (no shepherd-ckpt-index-* or .lock in common .git)
refs: refs/shepherd/tasks/1/start refs/shepherd/tasks/2/start refs/shepherd/tasks/9/start
```

**Conclusion:** concurrent snapshots in different worktrees succeeded in all
20 runs (10 distinct-ref, 10 same-ref), with no leftover temporary index or
lock files. Worktrees share the common `.git` directory where `Take` creates a
random 8-byte-suffixed temporary index (`shepherd-ckpt-index-*`), and git
serializes ref updates with its own ref locks. `lockRepo` does not cover across
worktrees, but no conflict was observed under this test. Production should
still keep per-task refs distinct (same-ref race is not something to rely on)
and should not assume `lockRepo` serializes worktree operations.

### B4. Worktree location: config directory vs beside project folder

Two locations were tested with identical fixtures (both under the same
temporary filesystem in this environment; cross-filesystem/mount placement was
**not measured**):

- **config-dir**: `<config-dir>/worktrees/project/thread-1`
- **beside-project**: `<project-parent>/project.worktrees/thread-1`

Measured (ranges across the first run and the script re-run; wall seconds):

| Operation | config-dir | beside-project |
|---|---|---|
| `git worktree add` | 0.011–0.012 s | 0.012–0.013 s |
| copy `.env` (620 B) | 0.003 s | 0.003 s |
| `cp -a node_modules` (1.96 MB, 965 files) | 0.043–0.044 s | 0.041–0.045 s |
| symlink `node_modules` | 0.003 s | 0.002–0.003 s |
| `npm ci` (one package) | 0.716–0.747 s | 0.733–0.737 s |
| `npm run build` | 0.83–0.85 s | 0.81–0.83 s |
| `go build` with shared default GOCACHE | 0.465–0.467 s | 0.458–0.486 s |
| `go build` with empty GOCACHE | 10.86–11.54 s | 10.62–10.93 s |
| observed absolute path length | 56 chars (first run) | 54 chars (first run) |

Both locations ran Go builds, `npm ci`, `npm run build` and symlinked
`node_modules` successfully. The path-length difference depends on the chosen
base directory (the re-run with a longer temp base gave 81 vs 79 chars). **Not
measured: Windows.** On Windows, the 260-character legacy `MAX_PATH` limit is a
real risk for
`<profile-config-dir>\worktrees\<project>\<thread>\<nested repo path>` and for
node_modules trees; we could not run Windows, so no Windows path result is
claimed.

**Recommendation:** put worktrees **beside the project folder**, e.g.
`<parent>/<project>.worktrees/<thread>` (or a sibling short-name directory),
when the parent is writable. Reasons: same filesystem/mount as the project
(cheap rename/hardlink behavior and no cross-device surprises), shorter path
than a profile/config directory, and it is visibly associated with the
project. Never place the worktrees directory inside the project working tree
(it would be included in `checkpoint.Take` snapshots or pollute status). Use
`<config-dir>/worktrees/<project>/<thread>` only as a fallback when the project
parent is not writable. Keep thread/worktree names short, especially for
Windows.

---

## C. Merging a finished worktree into the project folder

Two methods were compared with identical fixtures for every scenario.

The common setup:

```bash
S=$($TMPDIR/probe take "$P" refs/shepherd/tasks/1/start)   # start snapshot (may include uncommitted work)
git worktree add -q -b thread/1 "$W" "$S"
# ... agent edits/commits in $W ...
T=$($TMPDIR/probe take "$W" refs/shepherd/tasks/1/end)     # end snapshot commit
```

**Method A — merge-tree + apply (same mechanism as `checkpoint.Transplant`):**

```bash
$TMPDIR/probe transplant "$P" "$S" "$T"
# inside checkpoint.Transplant:
#   pre := snapshot of current project working tree (Take)
#   git merge-tree --write-tree -z --name-only --merge-base=$S <pre-sha> <T>
#   exit 0 -> tree; git diff --binary --full-index <pre-sha> <result-tree> | git apply --check - && git apply -
#   exit 1 -> ConflictError{Paths: parsed conflict paths}; working tree untouched
# no commit, no HEAD/branch/index update
```

**Method B — commit the end snapshot on the worktree branch, then `git merge`:**

```bash
git -C "$W" update-ref refs/heads/thread/1 "$T"   # makes T (or agent commits below it) the branch tip
git -C "$P" merge --no-edit thread/1
```

### Scenario comparison

All results below are from the identical `c.py` script (Appendix). "Unchanged"
means the project working tree, index and HEAD were unchanged by the merge
attempt. Exit codes shown are for `Transplant` (wrapper) / `git merge`.

| # | Scenario | Method A (merge-tree + apply) | Method B (`git merge`) |
|---|---|---|---|
| 1 | Different files: agent edits `a.txt`; project clean | Success (`changed=true`, files `[a.txt modified]`). HEAD unchanged (`base`), index untouched, working tree ` M a.txt`; `a.txt` has agent content. | Fast-forward `Updating base..end` exit 0; main/HEAD moves to snapshot commits; clean status; history includes start snapshot + end snapshot commits. |
| 2 | Same file, different lines; project has uncommitted edit on another line (`line9`) | Success; merged file has both `line2-agent` and `line9-user`. HEAD/index untouched; status ` M f.txt`. | **Refused** exit 1: `error: Your local changes to the following files would be overwritten by merge: f.txt`. Project unchanged. |
| 3 | Same line conflict; project committed `line2-user`, agent has `line2-agent` | Conflict: `changed=false, conflict=["f.txt"]`, `checkpoint transplant conflict: f.txt` (merge-tree exit 1). Project tree untouched (still `line2-user`); HEAD unchanged. | Conflict exit 1: `CONFLICT (content): Merge conflict in f.txt`; working tree has `<<<<<<< HEAD ... >>>>>>> thread/1` markers; status `UU f.txt`; index has stages 1/2/3; `MERGE_HEAD` set. |
| 3b | Same line conflict; project change is uncommitted | Conflict `[f.txt]`; project tree untouched (still `line2-user`). | **Refused** exit 1 (local changes overwritten); project unchanged; no `MERGE_HEAD`. |
| 4a | Project dirty on a different file (`b.txt`) plus untracked `untracked-user.txt` | Success; `a.txt` updated; `b.txt` user edit and untracked file preserved; HEAD/index untouched; status ` M a.txt`, ` M b.txt`, `?? untracked-user.txt`. | Fast-forward succeeded because branch only changes `a.txt`; `b.txt` stayed dirty and untracked file stayed; HEAD/main advanced; index updated for `a.txt`. |
| 4b | Project dirty on same file, different line | Success; both edits present (`line2-agent`, `line9-user`); HEAD/index untouched. | **Refused** exit 1 (`Your local changes ... f.txt`); project unchanged. |
| 5 | Agent made 2 commits in worktree plus left `c.txt` uncommitted | `changed=true` files `a.txt`, `c.txt`; content includes committed and uncommitted changes; **no agent commit history**; HEAD remains `base`; status ` M a.txt`, ` M c.txt`. | Fast-forward to end snapshot: main history includes `probe snapshot` (start), `agent commit 1`, `agent commit 2`, `probe snapshot` (end); clean status; agent commits preserved (plus mechanical snapshot commits). |
| 6a | Stale start: threads 1 and 2 start from two snapshots of same base; merge thread 1, then thread 2; different files | Both merges succeed sequentially; thread 2 uses its own start snapshot S2 as merge base against current project snapshot; both edits present; HEAD unchanged; status ` M a.txt`, ` M b.txt`. | Thread 1 fast-forwards (exit 0); thread 2 `Merge made by the 'ort' strategy` (merge commit) exit 0. Project history: merge commit, thread/1 snapshot, thread/2 snapshot, start snapshots. Merge base between main and thread 2 is the original base HEAD, not S2. |
| 6b | Stale start, same line | Thread 1 applies; thread 2 returns ConflictError `["a.txt"]`; tree stays at thread 1's result. | Thread 1 fast-forwards; thread 2 conflict exit 1, `UU a.txt` conflict markers `a2-t1` vs `a2-t2`, `MERGE_HEAD` set. |
| 7 | File delete (`del.txt`) and rename (`old.txt` -> `new.txt`) | Success; files `[del.txt deleted, old.txt -> new.txt renamed]`; working tree has content `new.txt`, `del.txt` gone; status shows ` D del.txt`, ` D old.txt`, `?? new.txt` (index untouched, rename unstaged); HEAD unchanged. | Fast-forward exit 0; git reports `delete mode 100644 del.txt` and `rename old.txt => new.txt (100%)`; clean status; HEAD advanced. |
| 7b | Delete vs modify conflict: project committed an edit to `del.txt`, agent deleted it | Conflict `["del.txt"]`; project tree untouched (keeps `d3-user` content). | `CONFLICT (modify/delete): del.txt deleted in thread/1 and modified in HEAD`; exit 1; `UD del.txt`; unmerged stages 1/2; `MERGE_HEAD` set; HEAD's content left in tree. |
| 8 | Revert relationship: reverse transplant `end -> start` after merge | After merge: working tree has `a1-agent`, HEAD `base`. Reverse `Transplant(base=T,target=S)` succeeds -> `a.txt` back to `a1`, status clean, HEAD still `base`. | After merge: HEAD is the end snapshot commit (agent change committed). Reverse Transplant succeeds in the working tree (`a.txt` -> `a1`) but status is ` M a.txt` because HEAD still contains the agent change; project history still contains the agent commit. |

### Conflict detection, state left behind, agent commits, revert

- **Conflict detection**
  - A: `git merge-tree --write-tree -z --name-only --merge-base=<S> <pre-snapshot> <T>`.
    Exit `0` returns a tree; exit `1` returns conflict paths in the NUL list
    after the tree hash (observed `["f.txt"]`, `["del.txt"]`, `["a.txt"]`);
    other exit codes are git errors. `checkpoint.Transplant` returns
    `*checkpoint.ConflictError` and does not touch the working tree.
  - B: `git merge` exit `1` with conflict output; conflict paths from
    `git diff --name-only --diff-filter=U` / `git ls-files -u` (observed `UU
    f.txt`, `UD del.txt`); conflict markers written into the project working
    tree; `MERGE_HEAD` exists and index has unmerged stages. A separate exit-1
    case is a refusal before merging (`Your local changes ... would be
    overwritten`) — no `MERGE_HEAD`, tree unchanged.
- **What remains in project folder / index / branch**
  - A: HEAD, current branch, index and untracked/ignored files are untouched.
    Successful changes are unstaged working-tree edits (` M`, new `??`, delete
    ` D`). A conflict leaves the working tree exactly as it was.
  - B: on success HEAD and the current branch move forward (fast-forward or a
    merge commit) and the index is updated to match; user's unrelated dirty
    files remain dirty. On conflict the repository is left mid-merge
    (markers, unmerged index, `MERGE_HEAD`) until resolved or aborted. B
    refuses when the project has uncommitted edits in the same file even if
    the lines differ.
- **Agent commits**
  - A never imports commit objects or authorship: the end snapshot tree is
    diffed against the start tree and applied as working-tree changes. Commits
    and uncommitted edits both end up as file changes in the project folder.
  - B includes agent commits in project history; because the branch was
    created from a snapshot commit (parent = project HEAD) and the end
    snapshot is another commit, the history also includes the mechanical
    `probe snapshot` commits unless the implementation rewrites/squashes them.
    This makes project branch history differ from what parallel=1 leaves.
- **Relation to `internal/taskrevert`**
  - `taskrevert.Revert` calls `checkpoint.Transplant(ctx, t.CheckpointDir,
    t.CheckpointEnd, t.CheckpointStart, ...)` and never commits; `Undo` uses
    the same Transplant with the revert snapshots. Method A uses that same
    no-commit transplant model, so reverting a merged change is a working-tree
    operation consistent with today's behavior (demonstrated in scenario 8).
  - Under B, project HEAD/branch now contains commits carrying the change;
    a working-tree revert leaves ` M` files against those commits, and future
    checkouts/merges can reintroduce the committed change. Method B does not
    fit taskrevert's "working tree only, no commits/branches" contract.
  - Code inspection note (not executed end-to-end; DB/queue were not run):
    `taskrevert.ensureNoRunningTask` compares repository top levels via
    `checkpoint.Probe(other.CheckpointDir)`, which are different for different
    worktrees. With parallel worktrees the guard would not see a running task
    in another worktree, and `t.CheckpointDir` must be defined as either the
    thread worktree or the project folder consistently. Stage 2's checkpoint
    issue (#20) must revisit this. Also full revert API/CLI tests were not run.

### Recommendation: Method A (merge-tree + apply)

Choose **A** and implement it as the automatic merge for a finished thread:

1. It works with a dirty project folder, preserving unrelated uncommitted and
   untracked files, and it merges non-overlapping lines of the same file
   (scenarios 2, 4a, 4b). Method B refuses those (2, 4b).
2. Conflict is detected without modifying the project folder (3, 7b).
   Method B leaves conflict markers, unmerged index entries and `MERGE_HEAD` in
   the shared project folder; with several threads and checkpoint snapshots
   this state would leak into other tasks. A simply reports conflict paths and
   the UI can mark the thread as "conflict / needs confirmation".
3. It never changes HEAD, branches, or the user's index, matching
   `checkpoint`'s existing contract and `taskrevert`'s no-commit revert.
4. It uses the thread's actual start snapshot as merge base even when another
   thread merged first (6a/6b), whereas B's merge base is derived from commit
   ancestry (the old base HEAD, with snapshot commits on both sides).
5. User-visible result matches parallel=1 for normal (uncommitted) agent work:
   finished changes appear in the project folder as working-tree changes.
   Tradeoff: agent commits are flattened into file changes and are not added to
   project history. If preserving agent commit history later becomes a hard
   requirement, that would be a separate design change; it was not required by
   the confirmed decision and B's history pollution/cost is worse in the
   measured scenarios.

Implementation notes for stage 2:

- Serialize merges/transplants into the same project folder with a lock keyed
  by the repository common directory (or the project folder), not only by
  worktree top (`lockRepo(top)` does not serialize different worktrees).
  Snapshot concurrency itself passed (B3), but merge is a read-modify-write of
  the project working tree and must not run concurrently with another merge.
- Use the same start snapshot (`refs/shepherd/tasks/<id>/start` or the thread's
  recorded start SHA) as `--merge-base`, the current project snapshot as ours,
  and the worktree end snapshot as theirs; check `git apply --check` and treat
  failure as an error rather than corrupting state.
- Keep A's conflict path list for the UI/notification and leave the thread
  worktree intact so it can be retried or handed to the agent.
- Merge behavior with submodules, binary files/symlinks and huge repositories
  was **not measured**.

---

## D. Cost of untracked/ignored files and preparation recommendations

Fixture project (`d.py`, Appendix):

- `.env`: 620 bytes.
- `node_modules/`: 1,959,002 bytes in 965 files (one real npm package plus 80
  synthetic packages x 12 small files, to make copy cost visible).
- Go module (`go.mod` with `go 1.25.0`, a `main.go` importing `net/http` and
  `encoding/json`), Node build script requiring the installed package.
- `node_modules/` and `.env` are ignored by git; `package-lock.json` is present.

Measured (wall seconds, ranges across two runs):

| Operation | Cost | Notes |
|---|---|---|
| copy `.env` (`cp`) | 0.003 s | trivial; file 620 B |
| copy `node_modules` (`cp -a`) | 0.041–0.045 s | 1.96 MB / 965 files; cost scales with real dependency tree |
| symlink `node_modules` (`ln -s`) | 0.002–0.003 s | near-free; `npm run build` with symlink worked (0.81–0.85 s, rc 0) |
| reinstall via `npm ci` | 0.72–0.75 s | one real package (10,042 bytes / 5 files), cold in a fresh worktree; a real project installs more and may need network |
| `npm run build` after `npm ci` | 0.83–0.85 s | `build ok true` |
| `go build` with shared default GOCACHE | 0.46–0.49 s | project already built once; default `go env GOCACHE` is shared by all worktrees |
| `go build` with empty GOCACHE (cold) | 10.6–11.5 s | in a worktree |
| second `go build` in same worktree, same empty cache | 0.095–0.104 s | warm cache |
| `go build` in another worktree sharing that GOCACHE | 0.445–0.491 s | warm cache reused across worktrees |
| `go build` in project folder with empty GOCACHE | 10.9 s | first run; second build in another directory with same cache 0.476 s |

**Findings:**

- `.env` copy is negligible. `node_modules` copy is cheap for a small tree but
  grows linearly with real project size; symlink is essentially free; a clean
  reinstall costs more and requires the package manager/network (not tested
  offline). Do not run an install command through a shared symlink: it would
  write into the project's (or another thread's) `node_modules`.
- Go's build cache is shared by default across worktrees (`GOCACHE` is a user
  cache, not per checkout); a cold build costs ~10-11 s, while another worktree
  reusing the same cache is warm (~0.45 s). Do not isolate `GOCACHE` per
  worktree unless a task needs it.

**Recommendation for the stage 3 "worktree preparation command":**

- Run project-configured preparation commands right after `git worktree add`,
  with the working directory set to the worktree's **run folder** (including
  any `prefix` subfolder) and environment variables exposing at least the
  project folder, worktree root, run folder and thread/task id. Treat a
  preparation failure as a failed start with a clear message (do not silently
  continue).
- Suggested built-in defaults (all configurable, no new dependency):
  1. **Local config files** (`.env`, similar explicitly listed ignored files):
     copy from the project folder. Never commit them.
  2. **`node_modules`**: prefer `symlink` when builds are read-only/fast
     feedback and a shared tree is safe; use `npm ci` (or the project's
     package-manager install) for isolation/reproducibility; copy only for
     small trees. Make the mode per project, and warn that install must not
     target a symlinked/read-only shared tree.
  3. **Go**: leave `GOCACHE`/module cache shared (default behavior), no copy;
     expose it unchanged in the preparation environment.
  4. **Submodules/nested repos**: if needed, add an explicit
     `git submodule update --init` (or equivalent) preparation command; they
     are empty in a fresh worktree otherwise.
- Document Windows path-length risk separately; no Windows measurements exist.

---

## Repository bundles

A project folder that is a plain folder with git repositories directly inside
it (for example `api`, `web`, `docs`) is a **repository bundle**. The decision
and the repository list come from one function,
`worktree.Classify(ctx, projectDir)`: it returns `ProjectSingleRepository`,
`ProjectRepositoryBundle` with repository names sorted, or
`ProjectNotRepository` with a one-line reason.

Rules:

- **Single repository**: `checkpoint.Probe` succeeds for the project folder
  (the folder is inside a git working tree). A subfolder of one repository is
  still a single repository.
- **Bundle**: `checkpoint.Probe` says the folder is not a git working tree and
  one or more direct child folders are the top level of a git working tree.
  A child counts when its `.git` is a folder or a regular file; its own folder
  is the repository top level. Folders two or more levels deep are not
  considered.
- **Skipped folders**: symlink folders are skipped. Hidden folders (names
  starting with `.`) are skipped because they are git metadata or editor/tool
  config folders (`.git`, `.vscode`, `.idea`) rather than project
  repositories. `node_modules` dependency folders and shepherd worktree
  roots (`<name>.worktrees`) are skipped too. Scanning is capped at
  `maxScannedEntries` (1000) direct entries, the same bound as before.
- **Repository names**: a name must be both a safe path segment and a safe git
  ref component. Korean names and names with internal spaces are supported
  (`웹 앱`, `api 서버`). Leading/trailing spaces, a leading dot, a trailing dot,
  a `.lock` suffix, `..`, `@{`, control characters, a leading `-`, `@`, and
  the characters `/\:*?"<>|~^[` are rejected. A child repository with an
  unusable name makes the whole folder `ProjectNotRepository` and the reason
  names that folder.
- `Supported` returns true for a bundle when `checkpoint.CheckGitVersion`
  passes, every repository directly inside the project folder passes
  `checkpoint.Probe`, and every repository has its own common git directory; a
  failing repository makes it false with a reason naming that repository (for
  example `repository web: ...`). Two child folders that are working trees of
  the same repository (`checkpoint.CommonGitDir` equal, for example a linked
  worktree) make it false with `repositories app and app-hotfix are working
  trees of the same repository`. `GET /api/projects/:name`
  lists the bundle's sorted child repository names in `repositories` (an empty
  list for a single repository or a folder without one) and reports support as
  `parallel_supported` with `parallel_unsupported_reason`; `PATCH` accepts
  parallelism 2 or more for a supported bundle and refuses it for two child
  folders that are working trees of the same repository, naming both folders.
  The project settings screen
  shows a notice in its Parallelism section for a supported bundle: the number
  of repositories, their names, and the outside-file rule below.

Layout and behaviour:

- **Layout**: one conversation key gets `<Root>/<Project>/<Key>/<repo>` for
  every repository, and the run folder is `<Root>/<Project>/<Key>`. Each
  repository has branch `shepherd/<Key>` and baseline ref
  `refs/shepherd/worktrees/<Key>/base`, the same names as a single repository.
  Because sibling repositories keep the same relative placement as in the
  project folder, `../api/schema.json` from `web` reads the same bundle's
  `api`.
- **Ensure**: each missing repository worktree starts from a snapshot of that
  repository's current working state, including uncommitted and untracked
  changes; the package takes the snapshot itself (under the repository lock),
  so `StartPoint` is used only for a single repository. Calling Ensure again
  with the same key reuses existing worktrees, adds a repository that appeared
  in the project folder later from its snapshot, and completes a bundle that
  was created only partway by an earlier failed call. If a repository's
  worktree folder was removed while its branch remains, stale metadata is
  pruned and the branch is moved to that repository's recorded baseline ref
  before the worktree is added, so changes already merged into the project
  folder are not reverted by the next `Merge`; unmerged commits on the branch
  are discarded with the missing folder. Without a baseline ref the worktree
  is recreated from the branch. The same rule applies to a single
  repository's `Ensure`. The task output reports `🌳 worktree folder was
  missing; recreated from the last merged state`, and a thread in `pending`
  or `conflict` merge state returns to `none` because its unmerged worktree
  changes are gone. A repository removed from the project folder is left
  untouched in the bundle folder. Errors such as `ErrPathOccupied` and
  `ErrBranchInUse` include the repository name.
- **Find / List / Dirty**: `Find` reports the bundle only when every current
  repository has the managed worktree for the key. `List` returns one item per
  bundle (not one per repository) and excludes user worktrees and branches.
  `Dirty` is true when any repository's worktree has uncommitted or untracked
  changes, except paths recorded as setup outputs for that repository (mapped
  to repository-relative paths; baseline-tree paths are never excluded).
  Files outside the repositories are not counted. `Branches` returns the
  sorted union of `shepherd/` keys across repositories;
  `HasUnmergedChanges` is true when any repository has unmerged changes (using
  the same setup excludes and ignoring outside files); `ProjectRoot` is
  unchanged.
- **Preparation (`worktree_setup`)**: `RunSetup` works for a bundle with the
  bundle folder as `WorkDir`. `copy` and `link` paths are relative to the
  project folder and land at the same relative path in the bundle whether the
  path is inside a repository (`api/.env`) or outside every repository
  (`docker-compose.yml`, `CLAUDE.md`); folders are supported. `run` steps
  execute in the bundle folder with the same environment variables as a single
  repository. Completion (`Done`), the step-list hash, `Force`, and rerunning
  from the first step after a failure follow the single-repository rules. A
  `copy`/`link` target already in that repository's baseline tree is skipped
  and never excluded; a `run` step that changes a baseline path in any
  repository fails the setup with the project-folder path in the reason.
  Setup-created paths inside a repository are excluded from that repository's
  snapshots, dirty check, merge and unmerged check. The bundle state record is
  stored at `<bundle folder>/.shepherd-setup/state.json`: it sits outside every
  repository worktree (so it enters no snapshot or merge), is hidden and
  reserved from setup paths, is skipped by the outside-file scan and by
  `Remove`'s leftover check, and is deleted with the bundle folder. Each
  repository worktree also keeps its own completion record in its git admin
  directory; setup reruns when any current repository has no matching
  completed record, for example a repository recreated after its folder was
  removed or a repository added by a later sync.
- **Outside-repository files**: only repository worktrees are created
  automatically in a bundle; files and folders outside the repositories
  (`docker-compose.yml`, `.env`, `CLAUDE.md`) enter only through `copy`/`link`
  setup steps. They are never merged. `Manager.OutsideChanges(ctx, projectDir,
  key)` returns an `OutsideReport` whose `Files` are project-folder-relative
  paths of files the conversation created outside the repositories plus
  copied files whose content changed after setup; unchanged copies, `link`
  paths while they are still symbolic links (they point at the project
  original) and `run` outputs are left out. The state record keeps one entry
  per file, by what the steps actually did. A file a `copy` step wrote is a
  copy, recorded with the digest of the content setup left there: what the
  copy step wrote, or what a `run` step of the same or a later setup run made
  of it, so a `run` step that rewrites a copied `.env` on every setup run does
  not turn it into a reported change. A file copied through overlapping paths
  (`tools/app.ini`, later `tools`) still has that one digest. Any other file a
  `run` step creates or changes is a run output and stays one when the
  conversation edits it later; a folder the steps create is recorded as well.
  A `link` step replaces whatever was at its path, and the records of the
  files under that path go with it. Files the conversation had already
  created or changed before a setup run stay conversation changes unless a
  copy step overwrote them or a link step replaced them. When setup runs again
  (changed step list, `Force`, a retry after a failure, or a repository that
  was added or recreated), every copy step that runs overwrites its files in
  the bundle with the project source, the same as a single repository, so a
  conversation edit of such a file is lost and leaves the list. An edit of a
  copied file stays in the list only where no copy step rewrites the file (the
  step left the list, its source is gone, or the run failed before reaching
  it); a new file the conversation created in a copied folder is not in the
  project source, so copy steps leave it alone and it stays in the list. The
  scan is capped at `maxBundleOutsideScanEntries` (1000 entries) and sets
  `Truncated` when it stops early so callers know the list may be incomplete;
  the same cap applies to the number of recorded copies, and the files of a
  copy step that did not fit in the record are left out while `Truncated` is
  set. Hitting the cap in any setup scan or record is kept on the bundle and
  keeps `Truncated` set on later reports. A folder or file the scan cannot read
  because of permissions (for example a folder a container created as another
  user, mode 0700, or mode 000) is skipped instead of failing the scan: the
  scan continues with the rest of the bundle, and `OutsideChanges` returns the
  readable files with `Truncated` set. Only permission errors are skipped, as
  a folder written by another user or a container is an expected state; other
  read errors still fail rather than hiding a broken filesystem. A setup with a
  `run` step still runs its steps when the pre- or post-scan meets an
  unreadable folder or file, and records `Truncated` on the bundle; like the
  cap, that keeps `Truncated` set on later reports. Records under a path that
  cannot be inspected because of permissions are kept, so restoring permissions
  does not turn a setup output into a reported change. A setup with only
  `copy`/`link` steps does not scan the outside tree.
  `Dirty` and `HasUnmergedChanges` do not count outside files because there
  is nothing to merge, so closing a conversation discards outside changes
  with the bundle (`Remove` with `Force`, or without it when there are no
  reported changes); callers warn with `OutsideChanges` before closing so
  those changes are not lost silently.
- **Remove**: removes every repository's worktree, the optional
  `shepherd/<Key>` branch and baseline ref (`DeleteBranch`), applies
  `ResetBranchToBaseline` per repository, prunes stale worktree metadata per
  repository, and removes the bundle folder itself including its setup state
  and files left outside the repositories. Without `Force`, `Remove` refuses
  with `ErrDirtyWorktree` when any repository worktree is dirty (setup outputs
  inside repositories excluded), when `OutsideChanges` reports a file (a new
  outside file or a copied file whose content changed), when the outside scan
  is truncated (the entry limit or an unreadable folder or file, including a
  setup scan that hit one and was kept on the bundle), or when the bundle
  folder holds other unmanaged content (for example a repository that
  disappeared from the project folder). Unchanged setup copies, link paths,
  `run` outputs (files and the folders a `run` step created, empty ones
  included) and the internal `.shepherd-setup` record do not block a non-forced
  `Remove`, however many times setup has run. `Force` removes everything. On a
  bundle it removes the repository worktrees, branches and baseline refs
  before the bundle folder; if a folder outside the repositories cannot be
  removed (for example mode 000 owned by another user), the call fails
  removing the bundle folder with an error that names the remaining path (for
  example `remove bundle folder <bundle folder>: openfdat <bundle folder>/data/pg: permission denied`).
  The repository worktrees, branches and baseline refs are already gone, the
  other readable bundle content is gone, and the bundle folder with the
  unreadable folder and its parent stays. A later call finds no repository
  worktree for the key and returns nil without removing that folder. Removing a
  missing bundle is not an error.
- **Locking**: repositories are locked per common git directory
  (`checkpoint.LockRepo`) in repository-name order; releasing happens in
  reverse order.
- **Merge**: `Merge` snapshots every repository (the project repository as
  pre, the bundle worktree repository as end), resolves each repository's own
  baseline ref, and runs `git merge-tree --write-tree` followed by
  `git apply --check` for every changed repository before touching any folder.
  A repository whose worktree tree equals its baseline tree is skipped. If any
  repository conflicts, the result is `Conflict` with project-folder paths
  (`web/f.txt`), nothing is applied and no baseline moves; the project folder
  and bundle stay byte-for-byte unchanged. If all repositories are clean, only
  repositories with changes are applied with `git apply` (no `--index`) and
  their baselines move to the worktree snapshot. `Files` uses project-folder
  paths, and `UpToDate` means no repository changed. `Result.Repositories`
  carries per-repository `Pre` and `Post` snapshots in repository-name order;
  top-level `Result.Pre` and `Result.Post` stay empty for a bundle. Project
  HEAD, branches and the user's index are untouched, user uncommitted/staged
  changes survive, and conversation commits inside a bundle are flattened into
  working-tree changes. `DryRun` stops before applying and leaves folders and
  baselines alone.
- **Sync**: the same all-or-nothing check and apply in the other direction
  (project repository snapshot into each bundle worktree, keeping unmerged
  worktree changes). A conflict returns `Conflict` with project-folder paths
  and leaves every bundle worktree and the project folder unchanged. A
  repository added to the project folder after the bundle was created is added
  to the bundle from its project snapshot following the `Ensure` rule, but not
  on a `Conflict` or `DryRun` call. If a repository's bundle worktree folder is
  missing or prunable while its branch still exists, `Sync` returns
  `ErrWorktreeNotFound` instead of recreating it; the caller runs `Ensure`, which
  resets the branch to its baseline ref before recreating, so a dry run or a
  conflict cannot recreate the worktree over changes that were already merged.
- **SyncWithMarkers**: conflicting repositories receive the merge result with
  git conflict markers, and the remaining repositories receive clean project
  changes; conflicts use project-folder paths. All repository patches are
  applied before any baseline moves; if a later repository fails to apply, no
  baseline moves and calling `SyncWithMarkers` again still reports the
  conflicts (earlier patches are not rolled back). Each repository's baseline
  then advances to its project snapshot, so resolving the markers in place and
  calling `Merge` finishes cleanly. The project folder is never changed.
- **Apply failure**: if applying fails after a repository was applied (for
  example an I/O error or a failed post snapshot), the error names the applied
  and not-applied repositories, for example `applied: api; not applied: docs, web`.
  Applied repositories keep their moved baselines. The failed call also returns
  `Result.Repositories` with the snapshots collected so far: an applied
  repository keeps its `Pre`, and its `Post` when the post snapshot succeeded.
  Calling `Merge` again skips them and applies only the remaining repositories,
  so the same change is not applied twice. This is a no-rollback policy:
  rolling back would require reversing a possibly partial `git apply`, which
  can fail for the same reason the apply failed.
- **Dispatcher integration**: when a bundle project's parallelism is 2 or
  more, `beginWorktreeRun` creates the bundle if missing (each repository starts
  from its own snapshot, not from a snapshot of the project folder), syncs it
  if present, and runs in the bundle folder (`SHEPHERD_WORKTREE` is that folder,
  `SHEPHERD_PROJECT_DIR` is the project folder). A sync conflict sets the
  thread to `conflict` and does not start the run. A conflicting thread's
  resolution task uses `SyncWithMarkers`; its prompt lists project-folder paths
  (`web/f.txt`), which match the bundle folder as the run folder, and its
  `RunSetup` executes in the bundle folder. The thread's session is saved with
  the bundle folder as `session_dir`, so a second task of the same thread reuses
  the same bundle and session. Task checkpoints run for every repository in the
  bundle: start snapshots are taken with `worktree.Classify`'s repository list,
  end snapshots use the same list (a repository removed before the end fails
  the end snapshot naming it, a repository added during the task is not included
  in that task's snapshots), each repository gets the task's start/end refs,
  and a failure in one repository is all-or-nothing for the bundle with a
  `checkpoint_error` naming the repository. Task changes, diffs, patches, live
  changes, revert, and undo revert use project-folder paths; revert checks all
  repositories before applying any and conflict lists use project-folder paths.
  On success `mergeWorktreeRun`
  merges every repository all-or-nothing, records `merged`/`none`/`conflict`,
  prints `🔀 merged N file(s) in M repositories into the project folder`
  (`in 1 repository` when M is 1), and
  after that line prints `🔀 N file(s) outside the repositories were not merged: …`
  when `OutsideChanges` reports files (with `(scan truncated)` when the report
  is truncated by the entry limit or an unreadable folder or file). On
  conflict the thread's `merge_detail` holds project-folder
  paths such as `web/f.txt` and no project repository changes. A failed or
  stopped run whose bundle is dirty sets the thread `pending` before the task
  takes its terminal status, recovery marks it pending through the same
  `markThreadsPendingForRecoveredWorktrees` path, and the three conflict actions
  (`resolve`, retry merge, `discard`) end in the same states as a single
  repository. Thread delete, project delete (`force`), the pruner ("clean now"),
  the worktree list, and lowering parallelism (refused with 400 while a thread
  is `pending` or `conflict`) use the bundle-aware manager methods, so cleanup
  removes the bundle folder and every repository's worktree, `shepherd/` branch
  and baseline ref. If support is lost while parallelism is already 2 or more
  (all repositories removed or git starts refusing one), the run falls back to
  the project folder, prints the reason, and does not merge.
- **Layout changes**: a folder that changes between bundle and single
  repository is classified afresh on every call. Existing worktrees and branches
  of the old layout are not part of the new layout's managed list: a bundle
  worktree's branches live in its child repositories, and a single-repository
  worktree lives in the outer repository. The new layout's `Find` does not see
  them, and `List` reports none of the old worktrees. Verified behaviour:
  - *Bundle to single* (for example `git init` in the project folder): `List`
    is empty and prune leaves the old bundle folder alone. A new task for the
    same key fails with `ensure worktree: worktree path is already occupied:
    <Root>/<Project>/<Key>` instead of overwriting it, and a forced thread
    delete does not remove the old bundle folder or its unmerged changes
    either (the old branches live in the child repositories). A pruner that
    runs after the thread is gone sees the folder as an orphan: it removes it
    only when empty and keeps and logs it when it still holds files.
  - *Single to bundle* (for example removing the outer `.git` after a child
    repository appears): the bundle creates its repository worktree below the
    old single-repository worktree folder where that target does not exist,
    leaving the old worktree's other files in place at the bundle root. The
    next merge applies the new repository's changes, and `OutsideChanges`
    reports those old files (including the old `.git` file and tracked files
    such as `outer.txt`) after the merge line as files outside the repositories
    that were not merged; the project folder's own copies stay unchanged, and
    the old worktree's changed files remain in the bundle folder until it is
    removed (cleanup of the bundle then removes the whole bundle folder as
    usual).
- **Known limits**: a repository added to the project folder later is added by
  `Sync` (or `Ensure`), not by `Merge`; `Merge` requires the bundle to have a
  worktree for every current repository. A repository removed from the project
  folder is ignored by `Merge` and `HasUnmergedChanges`, so unmerged changes in
  its old bundle worktree are reported as `UpToDate` and false (`Remove` still
  requires `Force` while the bundle folder holds it). Files outside the
  repositories are not merged: preparation steps bring them in and
  `OutsideChanges` reports changes to them for the merge output. The bundle
  lock order is repository-name order,
  so two merges of the same project do not deadlock, but the lock is
  process-local and does not exclude external processes editing the same
  repositories. An apply failure is not rolled back, and the failed
  repository's working tree may need inspection if the filesystem error
  happened mid-patch. When the post snapshot itself fails, that repository's
  patch and moved baseline stay applied while its `Post` stays empty in the
  returned `Result.Repositories`, and a retry skips the repository. Viewing
  and reverting a task's changes for a bundle work per repository and are
  checked all-or-nothing (see Dispatcher integration). Two child folders that
  are working trees of the same repository (sharing one common git directory)
  are not supported: the branch and task ref names are per repository, so
  parallelism 2 or more is refused with a reason naming both folders, and a
  parallelism-1 bundle checkpoint is skipped with the same names in
  `checkpoint_error` and the log instead of letting one folder overwrite the
  other's task refs. A child folder whose `.git` is an empty folder still
  counts as a repository; it fails the git check, so parallelism is refused
  with `repository <name>: not inside a git working tree` and a parallelism-1
  bundle checkpoint is skipped with that reason. Windows was not measured (no
  test environment).

Measured on 2026-12-23 in the Linux worker container (git 2.47.3, small
repositories with one commit and one uncommitted file each, three runs per
size; `Ensure` then `Remove` with `DeleteBranch`):

| Repositories | Ensure create | Remove |
|---|---|---|
| 3 | 0.144–0.150 s | 0.111–0.113 s |
| 10 | 0.484–0.502 s | 0.363–0.375 s |

These times include the per-repository probes, snapshots, worktree add/remove,
branch and ref cleanup, and bundle-folder deletion. Windows was not measured
(no test environment); the design uses real folders and real worktrees and
does not rely on symlinks.

Bundle `Merge` was measured on the same date and container (3 runs per size,
small repositories with one commit, every repository changed in its bundle
worktree). The check phase is a `DryRun` `Merge` (snapshots of all
repositories, `merge-tree` and `git apply --check`). The apply phase is the
extra time of the real `Merge` over the `DryRun` (patch apply, post snapshot,
baseline ref update):

| Repositories | Check phase | Apply phase |
|---|---|---|
| 3 | 0.207–0.210 s | 0.088–0.092 s |
| 10 | 0.686–0.692 s | 0.289–0.304 s |

The tables above time single package calls. What a task pays from end to end
was measured through a running daemon on 2026-12-24 (same container, git
2.47.3, repositories on tmpfs, a stub provider CLI that answers at once, no
preparation steps, three runs per cell). **Start** is the time from the task's
`started_at` to the start of the provider process: creating the conversation's
worktrees or syncing them with the project folder, and the task's start
snapshots. **End** is the time from the exit of the provider process to the
task's `completed_at`: the end snapshots, the merge with its merge record, and
the outside-file report. With parallelism 1 the task runs in the project
folder, so those rows hold the snapshots alone.

| Project | Parallelism | Start: first task of a conversation | Start: later task, project folder changed in every repository | Start: later task, nothing to sync | End: every repository changed | End: one repository changed |
|---|---|---|---|---|---|---|
| Single repository | 1 | 0.082–0.098 s | — | — | 0.036–0.041 s | — |
| Bundle, 3 repositories | 1 | 0.105–0.121 s | — | — | 0.070–0.078 s | — |
| Bundle, 10 repositories | 1 | 0.255–0.267 s | — | — | 0.205–0.217 s | — |
| Single repository | 2 | 0.143–0.156 s | 0.184–0.190 s | 0.153–0.156 s | 0.136–0.144 s | 0.136–0.142 s |
| Bundle, 3 repositories | 2 | 0.275–0.293 s | 0.408–0.421 s | 0.294–0.301 s | 0.378–0.400 s | 0.313–0.324 s |
| Bundle, 10 repositories | 2 | 0.805–0.806 s | 1.270–1.279 s | 0.873–0.901 s | 1.251–1.267 s | 0.925–0.931 s |

The repositories above hold a handful of files. With 2,000 tracked files added
to every repository (parallelism 2):

| Project | Start: first task of a conversation | Start: later task, project folder changed in every repository | Start: later task, nothing to sync | End: every repository changed | End: one repository changed |
|---|---|---|---|---|---|
| Single repository | 0.360–0.378 s | 0.373–0.387 s | 0.276–0.288 s | 0.300–0.325 s | 0.305–0.311 s |
| Bundle, 3 repositories | 0.911–0.942 s | 0.983–1.000 s | 0.695–0.738 s | 0.825–0.872 s | 0.727–0.738 s |
| Bundle, 10 repositories | 2.853–2.917 s | 3.181–3.284 s | 2.171–2.326 s | 2.776–2.854 s | 2.237–2.334 s |

The time grows with the number of repositories, because the repositories are
handled one after another, and with the size of each repository. A task that
changed one repository still pays most of the end time of a task that changed
all of them (0.93 s against 1.25 s with 10 small repositories): every
repository is snapshotted and compared before the merge. Windows was not
measured (no test environment).

---

## Not measured / limitations

- **Claude Code memory recall and tool working directory on resume**: OAuth
  session is expired in the probe environment (`Failed to authenticate: OAuth
  session expired and could not be refreshed`). Session file creation, storage
  keying, lookup from another worktree/recreated path, and `--continue`
  behavior were measured; actual conversational recall was **not measured**.
  Re-run `session-claude.sh` after logging in; credentials were not sought or
  bypassed.
- **Pi, Grok, Codex, Antigravity**: binaries not installed; **not measured**.
- **OpenCode cross-directory resume**: the answer is generated and stored, but
  the CLI process hangs after it (no stdout/exit within 25-45 s) in version
  1.19.6; whether later versions fix this was not tested. Why OpenCode reported
  0 credentials yet served `opencode/big-pickle` was not investigated.
- **Windows**: path lengths, `MAX_PATH`, symlink/junction behavior and line
  endings were **not measured**. Path-length numbers above are POSIX temporary
  paths only.
- **Worktree location on different filesystems/mounts**: both measured
  locations were under the same temp filesystem; cross-mount behavior was
  **not measured**.
- **Merge edge cases**: binary files, symlinks, file modes, submodules/nested
  repos, huge trees and an empty-repository merge were **not measured**.
- **Merge locking between concurrent merges**: snapshot concurrency was tested,
  but two simultaneous merges/applies to the project folder were **not run**.
- **`internal/taskrevert` end-to-end**: only the underlying reverse Transplant
  was run directly; DB/queue/API revert and its guards were reviewed in code
  only (see C).
- **OpenCode `--continue`**, and provider CLIs' exact behavior when the
  worktree path is recreated with different content: not tested beyond the
  same-content recreate.

---

## Appendix: reproduction scripts

Save the scripts under any temporary directory and substitute `$TMPDIR` with
that directory. The Go helper imports the repository's `internal/checkpoint`
package, so build it from a temporary subdirectory inside the module checkout
(for example `probetmp/`), then remove that directory afterwards; do not commit
it.

### `probe.go` (temporary helper; build into `$TMPDIR/probe`)

```go
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/agurrrrr/shepherd/internal/checkpoint"
)

func main() {
	ctx := context.Background()
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: probe <probe|take|transplant> ...")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "probe":
		top, prefix, err := checkpoint.Probe(ctx, os.Args[2])
		out := map[string]any{"top": top, "prefix": prefix, "err": errString(err)}
		printJSON(out)
	case "take":
		dir, ref := os.Args[2], ""
		if len(os.Args) > 3 {
			ref = os.Args[3]
		}
		snap, err := checkpoint.Take(ctx, dir, ref, "probe snapshot")
		if err != nil {
			printJSON(map[string]any{"err": err.Error()})
			os.Exit(1)
		}
		printJSON(map[string]any{"commit": snap.Commit, "tree": snap.Tree, "head": snap.Head})
	case "transplant":
		dir, base, target := os.Args[2], os.Args[3], os.Args[4]
		dry := len(os.Args) > 5 && os.Args[5] == "dry"
		tr, err := checkpoint.Transplant(ctx, dir, base, target, "", "", dry)
		var ce *checkpoint.ConflictError
		out := map[string]any{"changed": false}
		if errors.As(err, &ce) {
			out["conflict"] = ce.Paths
			out["err"] = err.Error()
		} else if err != nil {
			out["err"] = err.Error()
		} else {
			out["changed"] = tr.Changed
			if tr.Pre != nil {
				out["pre"] = tr.Pre.Commit
			}
			if tr.Post != nil {
				out["post"] = tr.Post.Commit
			}
			files := []map[string]any{}
			for _, f := range tr.Files {
				files = append(files, map[string]any{"path": f.Path, "old": f.OldPath, "status": f.Status})
			}
			out["files"] = files
		}
		printJSON(out)
	case "concurrent":
		type job struct{ dir, ref string }
		jobs := []job{}
		for i := 2; i+1 < len(os.Args); i += 2 {
			jobs = append(jobs, job{os.Args[i], os.Args[i+1]})
		}
		var wg sync.WaitGroup
		outs := make([]string, len(jobs))
		errs := make([]string, len(jobs))
		for i, j := range jobs {
			wg.Add(1)
			go func(i int, j job) {
				defer wg.Done()
				snap, err := checkpoint.Take(ctx, j.dir, j.ref, "probe concurrent snapshot")
				if err != nil {
					errs[i] = err.Error()
					return
				}
				outs[i] = snap.Commit + " " + snap.Tree
			}(i, j)
		}
		wg.Wait()
		printJSON(map[string]any{"commits": outs, "errs": errs})
	default:
		fmt.Fprintln(os.Stderr, "unknown command")
		os.Exit(2)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func printJSON(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}
```

Build:

```bash
mkdir -p probetmp && cp "$TMPDIR/probe.go" probetmp/main.go
go build -o "$TMPDIR/probe" ./probetmp
rm -rf probetmp
```

### `b.sh` (B1-B3)

```bash
#!/usr/bin/env bash
# Requires: $TMPDIR/probe built from probe.go, git 2.47+, a repo checkout to run `go build` in.
set -u
ROOT="${TMPDIR:-/tmp}/shepherd-probe-B"
P="${TMPDIR:-/tmp}/probe"
rm -rf "$ROOT"; mkdir -p "$ROOT"
gitc() { git -c user.email=t@example.com -c user.name=T "$@"; }
snapsha() { python3 -c 'import json,sys;print(json.load(sys.stdin)["commit"])'; }

echo "=== B1 snapshot start point ==="
mkdir -p "$ROOT/b1"; cd "$ROOT/b1"; git init -q
printf 'v1\n' > tracked.txt; printf '.env\nnode_modules/\n' > .gitignore
git add tracked.txt .gitignore; gitc commit -qm base
printf 'v2\n' > tracked.txt; printf 'new\n' > newfile.txt; printf 'SECRET=1\n' > .env
mkdir -p node_modules/pkg; printf 'module.exports=1\n' > node_modules/pkg/index.js
SNAP=$("$P" take "$ROOT/b1" refs/shepherd/tasks/1/start); echo "take=$SNAP"
SHA=$(echo "$SNAP" | snapsha)
echo "snapshot files: $(git ls-tree -r --name-only "$SHA" | tr '\n' ' ')"
git worktree add -q -b task/1 "$ROOT/b1-wt" "$SHA"; echo "worktree add rc=$?"
(cd "$ROOT/b1-wt" && echo "wt files: $(ls -A | tr '\n' ' ')" && echo "tracked=$(cat tracked.txt) newfile=$(test -f newfile.txt && echo present || echo missing) dotenv=$(test -e .env && echo present || echo absent) node_modules=$(test -e node_modules && echo present || echo absent)" && echo "wt status: [$(git status --porcelain)]")
echo "project status: [$(cd "$ROOT/b1" && git status --porcelain | tr '\n' ';')]"

echo; echo "=== B2a no-commit repo ==="
mkdir -p "$ROOT/b2a"; cd "$ROOT/b2a"; git init -q
printf 'hello\n' > a.txt; printf '.gitignore\nignored.txt\n' > .gitignore; printf 'x\n' > ignored.txt
SNAP=$("$P" take "$ROOT/b2a" refs/shepherd/tasks/1/start); echo "take=$SNAP"
SHA=$(echo "$SNAP" | snapsha)
echo "parents=[$(git rev-list --parents -n1 "$SHA")] files=$(git ls-tree -r --name-only "$SHA" | tr '\n' ' ')"
git worktree add -q -b task/1 "$ROOT/b2a-wt" "$SHA"; echo "worktree add rc=$? content=$(cat "$ROOT/b2a-wt/a.txt")"
mkdir -p "$ROOT/b2a_empty"; cd "$ROOT/b2a_empty"; git init -q
SNAP=$("$P" take "$ROOT/b2a_empty" ""); echo "empty take=$SNAP"
ESHA=$(echo "$SNAP" | snapsha); git worktree add -q -b task/1 "$ROOT/b2a_empty-wt" "$ESHA"; echo "empty worktree add rc=$? entries=[$(ls -A "$ROOT/b2a_empty-wt" | tr '\n' ' ')]"

echo; echo "=== B2b project is a subfolder ==="
mkdir -p "$ROOT/b2b"; cd "$ROOT/b2b"; git init -q; mkdir -p sub other
printf 'sub-v1\n' > sub/f.txt; printf 'other-v1\n' > other/g.txt; git add .; gitc commit -qm base
printf 'sub-v2\n' > sub/f.txt; printf 'sub-new\n' > sub/new.txt
printf 'other-v2\n' > other/g.txt; printf 'other-new\n' > other/new.txt
echo "probe(sub)=$("$P" probe "$ROOT/b2b/sub")"
SNAP=$("$P" take "$ROOT/b2b/sub" refs/shepherd/tasks/1/start); echo "take(sub)=$SNAP"
SHA=$(echo "$SNAP" | snapsha)
echo "snapshot: $(git ls-tree -r --name-only "$SHA" | tr '\n' ' ') sub/f=$(git show $SHA:sub/f.txt) other/g=$(git show $SHA:other/g.txt)"
git worktree add -q -b task/1 "$ROOT/b2b-wt" "$SHA"; echo "worktree add rc=$?"
(cd "$ROOT/b2b-wt" && echo "root=[$(ls -A | tr '\n' ' ')] sub/f=$(cat sub/f.txt) other/g=$(cat other/g.txt) sub/new=$(test -f sub/new.txt && echo present || echo missing) other/new=$(test -f other/new.txt && echo present || echo missing)")

echo; echo "=== B2c nested repo / submodule ==="
for kind in committed empty; do
  mkdir -p "$ROOT/nested-$kind"; cd "$ROOT/nested-$kind"; git init -q; printf 'root\n' > root.txt; git add root.txt; gitc commit -qm base
  mkdir nested; (cd nested && git init -q && printf 'n\n' > n.txt)
  if [ "$kind" = committed ]; then (cd nested && git add n.txt && gitc commit -qm n1); fi
  SNAP=$("$P" take "$ROOT/nested-$kind" refs/shepherd/tasks/1/start); SHA=$(echo "$SNAP" | snapsha)
  git worktree add -q -b task/1 "$ROOT/nested-$kind-wt" "$SHA"
  echo "nested-$kind tree=[$(git ls-tree -r --name-only "$SHA" | tr '\n' ' ')] entry=$(git ls-tree "$SHA" nested | cut -f1) wt_nested=[$(ls -A "$ROOT/nested-$kind-wt/nested" 2>&1)]"
done
mkdir -p "$ROOT/both"; cd "$ROOT/both"; git init -q; printf 'root\n' > root.txt; git add root.txt; gitc commit -qm base
mkdir nested_ok nested_empty; (cd nested_ok && git init -q && printf 'o\n' > o.txt && git add o.txt && gitc commit -qm o); (cd nested_empty && git init -q && printf 'e\n' > e.txt)
SNAP=$("$P" take "$ROOT/both" refs/shepherd/tasks/1/start); echo "both take=$SNAP"; SHA=$(echo "$SNAP" | snapsha)
echo "both tree=[$(git ls-tree -r --name-only "$SHA" | tr '\n' ' ')]"
mkdir -p "$ROOT/submain" "$ROOT/subsrc"; cd "$ROOT/subsrc"; git init -q; printf 's1\n' > s.txt; git add s.txt; gitc commit -qm s1
cd "$ROOT/submain"; git init -q; printf 'top\n' > top.txt; git add top.txt; gitc commit -qm top
git -c protocol.file.allow=always submodule add -q "$ROOT/subsrc" sm; gitc commit -qm addsub
printf 's-uncommitted\n' > sm/s.txt
SNAP=$("$P" take "$ROOT/submain" refs/shepherd/tasks/2/start); SHA=$(echo "$SNAP" | snapsha)
echo "submodule tree entry: $(git ls-tree "$SHA" sm | cut -f1,2) status_before=[$(git -C sm status --porcelain)]"
git worktree add -q -b task/2 "$ROOT/submain-wt" "$SHA"; echo "wt sm entries=[$(ls -A "$ROOT/submain-wt/sm")] submodule_status=$(git -C "$ROOT/submain-wt" submodule status | head -1)"

echo; echo "=== B3 concurrent snapshots across two worktrees (one process) ==="
mkdir -p "$ROOT/b3"; cd "$ROOT/b3"; git init -q; printf 'base\n' > f.txt; git add f.txt; gitc commit -qm base
git worktree add -q -b b1 "$ROOT/b3-w1" HEAD; git worktree add -q -b b2 "$ROOT/b3-w2" HEAD
printf 'w1\n' > "$ROOT/b3-w1/f.txt"; printf 'w2\n' > "$ROOT/b3-w2/f.txt"
for i in $(seq 1 10); do
  "$P" concurrent "$ROOT/b3-w1" refs/shepherd/tasks/1/start "$ROOT/b3-w2" refs/shepherd/tasks/2/start | python3 -c 'import json,sys;d=json.load(sys.stdin);assert d["errs"]==["",""],d'
done
echo "distinct refs: 10/10 passed"
for i in $(seq 1 10); do
  "$P" concurrent "$ROOT/b3-w1" refs/shepherd/tasks/9/start "$ROOT/b3-w2" refs/shepherd/tasks/9/start | python3 -c 'import json,sys;d=json.load(sys.stdin);assert d["errs"]==["",""],d'
done
echo "same ref: 10/10 passed"
echo "leftover temp indexes: [$(ls -A "$ROOT/b3/.git" | grep -E 'shepherd-ckpt-index|\.lock' | tr '\n' ' ')]"
echo "refs: $(git -C "$ROOT/b3" for-each-ref refs/shepherd/tasks --format='%(refname)' | tr '\n' ' ')"
```

### `c.py` (C scenarios)

```python
import os, shutil, subprocess, json, textwrap, sys

ROOT = os.path.join(os.environ.get("TMPDIR", "/tmp"), "shepherd-probe-C")
PROBE = os.environ.get("PROBE", os.path.join(os.environ.get("TMPDIR", "/tmp"), "probe"))
ENV = dict(os.environ, GIT_TERMINAL_PROMPT="0")

def run(cmd, cwd, check=False, input=None):
    p = subprocess.run(cmd, cwd=cwd, env=ENV, input=input, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if check and p.returncode != 0:
        raise RuntimeError(f"cmd {cmd} in {cwd} rc={p.returncode} out={p.stdout} err={p.stderr}")
    return p

def git(cwd, *args, check=False, input=None):
    return run(["git", "-c", "user.email=t@example.com", "-c", "user.name=T", *args], cwd, check=check, input=input)

def init_repo(path, files, commit=True):
    os.makedirs(path, exist_ok=True)
    git(path, "init", "-q", "-b", "main", check=True)
    for name, content in files.items():
        full = os.path.join(path, name)
        os.makedirs(os.path.dirname(full), exist_ok=True)
        with open(full, "w") as f:
            f.write(content)
    if commit:
        git(path, "add", "-A", check=True)
        git(path, "commit", "-qm", "base", check=True)

def take(d, ref=""):
    args = [PROBE, "take", d] + ([ref] if ref else [])
    p = run(args, d)
    try:
        j = json.loads(p.stdout)
    except Exception:
        j = {"raw": p.stdout, "err_raw": p.stderr}
    if j.get("err"):
        raise RuntimeError(f"take failed: {j}")
    return j

def transplant(d, base, target):
    p = run([PROBE, "transplant", d, base, target], d)
    try:
        return p.returncode, json.loads(p.stdout)
    except Exception:
        return p.returncode, {"raw": p.stdout, "stderr": p.stderr}

def worktree_add(repo, wt, branch, sha):
    p = git(repo, "worktree", "add", "-q", "-b", branch, wt, sha)
    if p.returncode != 0:
        raise RuntimeError(f"worktree add failed: {p.stderr}")

def branch_of(d):
    p = git(d, "rev-parse", "--abbrev-ref", "HEAD")
    return p.stdout.strip()

def commit_in_wt(wt, msg):
    git(wt, "add", "-A", check=True)
    git(wt, "commit", "-qm", msg, check=True)

def end_snapshot(wt, task):
    return take(wt, f"refs/shepherd/tasks/{task}/end")["commit"]

def update_branch(wt, branch, sha):
    p = git(wt, "update-ref", f"refs/heads/{branch}", sha)
    if p.returncode != 0:
        raise RuntimeError(f"update-ref failed: {p.stderr}")

def merge_branch(repo, branch):
    p = git(repo, "merge", "--no-edit", branch)
    return p

def state(d):
    r = {}
    r["head"] = git(d, "log", "--oneline", "--decorate", "-n", "4").stdout.strip()
    r["branch"] = branch_of(d)
    r["status"] = git(d, "status", "--porcelain=v1").stdout.strip()
    r["staged"] = git(d, "diff", "--cached", "--name-only").stdout.strip()
    r["unstaged"] = git(d, "diff", "--name-only").stdout.strip()
    r["unmerged"] = git(d, "diff", "--name-only", "--diff-filter=U").stdout.strip()
    r["lsfiles_u"] = git(d, "ls-files", "-u").stdout.strip()
    r["merge_head"] = git(d, "rev-parse", "-q", "--verify", "MERGE_HEAD").stdout.strip()
    files = []
    for root, dirs, fs in os.walk(d):
        dirs[:] = [x for x in dirs if x != ".git"]
        for f in fs:
            full = os.path.join(root, f)
            rel = os.path.relpath(full, d)
            with open(full, "rb") as fh:
                content = fh.read()
            files.append([rel, content.decode("utf-8", "replace")])
    r["files"] = dict(sorted(files))
    return r

def scenario(name):
    base = os.path.join(ROOT, name)
    if os.path.exists(base):
        shutil.rmtree(base)
    os.makedirs(base)
    return base

results = {}

def record(name, method, info):
    results.setdefault(name, {})[method] = info
    print("\n########", name, method)
    print(json.dumps(info, indent=2, ensure_ascii=False))

LINES = lambda prefix, n: "".join(f"{prefix}{i}\n" for i in range(1, n+1))

# 1. different files
name="1-different-files"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"a.txt":"a1\na2\n","b.txt":"b1\nb2\n"})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    open(os.path.join(W,"a.txt"),"w").write("a1\na2-agent\n")
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        info["cmd"]=f"probe transplant {P} {S} {T}"
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T)
        p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 2. same file, different lines
name="2-same-file-different-lines"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"f.txt":LINES("line",10)})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    lines=LINES("line",10).splitlines(True); lines[1]="line2-agent\n"; open(os.path.join(W,"f.txt"),"w").write("".join(lines))
    # user changes another line in project folder while thread runs (uncommitted)
    lines=LINES("line",10).splitlines(True); lines[8]="line9-user\n"; open(os.path.join(P,"f.txt"),"w").write("".join(lines))
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 3. same line conflict (project change committed)
name="3-same-line-conflict-committed"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"f.txt":LINES("line",5)})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    lines=LINES("line",5).splitlines(True); lines[1]="line2-agent\n"; open(os.path.join(W,"f.txt"),"w").write("".join(lines))
    lines=LINES("line",5).splitlines(True); lines[1]="line2-user\n"; open(os.path.join(P,"f.txt"),"w").write("".join(lines))
    commit_in_wt(P,"user change")
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 3b. same line conflict, project change uncommitted
name="3b-same-line-conflict-uncommitted"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"f.txt":LINES("line",5)})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    lines=LINES("line",5).splitlines(True); lines[1]="line2-agent\n"; open(os.path.join(W,"f.txt"),"w").write("".join(lines))
    lines=LINES("line",5).splitlines(True); lines[1]="line2-user\n"; open(os.path.join(P,"f.txt"),"w").write("".join(lines))
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 4a. project folder dirty on a different file
name="4a-project-dirty-other-file"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"a.txt":"a1\n","b.txt":"b1\n"})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    open(os.path.join(W,"a.txt"),"w").write("a1-agent\n")
    open(os.path.join(P,"b.txt"),"w").write("b1-user\n")
    open(os.path.join(P,"untracked-user.txt"),"w").write("u\n")
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 4b. project folder dirty on same file different line
name="4b-project-dirty-same-file"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"f.txt":LINES("line",10)})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    lines=LINES("line",10).splitlines(True); lines[1]="line2-agent\n"; open(os.path.join(W,"f.txt"),"w").write("".join(lines))
    lines=LINES("line",10).splitlines(True); lines[8]="line9-user\n"; open(os.path.join(P,"f.txt"),"w").write("".join(lines))
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 5. agent committed in worktree (plus one uncommitted file)
name="5-agent-committed"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"a.txt":"a1\n","b.txt":"b1\n","c.txt":"c1\n"})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    open(os.path.join(W,"a.txt"),"w").write("a1-commit1\n")
    commit_in_wt(W,"agent commit 1")
    open(os.path.join(W,"a.txt"),"w").write("a1-commit2\n")
    commit_in_wt(W,"agent commit 2")
    open(os.path.join(W,"c.txt"),"w").write("c1-uncommitted\n")
    info={"wt_log_before": git(W,"log","--oneline","-n","6").stdout.strip()}
    T=end_snapshot(W,1)
    info["wt_log_after_snapshot"]=git(W,"log","--oneline","-n","6").stdout.strip()
    info["branch_tip_before"]=git(W,"rev-parse","refs/heads/thread/1").stdout.strip()
    info["end_snapshot"]=T
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 6. stale start point (two threads, second merges after first)
for variant in ("different-files","same-line"):
    name=f"6-stale-start-{variant}"
    b=scenario(name)
    for method in ("A-merge-tree","B-git-merge"):
        root=os.path.join(b,method); P=os.path.join(root,"repo"); W1=os.path.join(root,"wt1"); W2=os.path.join(root,"wt2")
        files={"a.txt":LINES("a",5),"b.txt":LINES("b",5)}
        init_repo(P, files)
        S1=take(P,"refs/shepherd/tasks/1/start")["commit"]
        S2=take(P,"refs/shepherd/tasks/2/start")["commit"]
        worktree_add(P,W1,"thread/1",S1); worktree_add(P,W2,"thread/2",S2)
        if variant=="different-files":
            open(os.path.join(W1,"a.txt"),"w").write(LINES("a",5).replace("a1\n","a1-t1\n"))
            open(os.path.join(W2,"b.txt"),"w").write(LINES("b",5).replace("b1\n","b1-t2\n"))
        else:
            open(os.path.join(W1,"a.txt"),"w").write(LINES("a",5).replace("a2\n","a2-t1\n"))
            open(os.path.join(W2,"a.txt"),"w").write(LINES("a",5).replace("a2\n","a2-t2\n"))
        T1=end_snapshot(W1,1); T2=end_snapshot(W2,2)
        info={"S1":S1,"S2":S2,"same_S":S1==S2,"T1":T1,"T2":T2}
        # merge thread1
        if method.startswith("A"):
            rc1,out1=transplant(P,S1,T1); info["merge1"]={"rc":rc1,"out":out1}
        else:
            update_branch(W1,"thread/1",T1); p=merge_branch(P,"thread/1"); info["merge1"]={"rc":p.returncode,"stdout":p.stdout.strip(),"stderr":p.stderr.strip()}
        # merge thread2 using its old start snapshot
        if method.startswith("A"):
            rc2,out2=transplant(P,S2,T2); info["merge2"]={"rc":rc2,"out":out2}
        else:
            update_branch(W2,"thread/2",T2); p=merge_branch(P,"thread/2"); info["merge2"]={"rc":p.returncode,"stdout":p.stdout.strip(),"stderr":p.stderr.strip()}
        info["state"]=state(P); record(name,method,info)

# 7. delete and rename
name="7-delete-rename"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"del.txt":"delete me\n","old.txt":LINES("r",10),"keep.txt":"keep\n"})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    os.remove(os.path.join(W,"del.txt"))
    os.rename(os.path.join(W,"old.txt"), os.path.join(W,"new.txt"))
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 7b. delete/modify conflict (project edited deleted file, committed)
name="7b-delete-modify-conflict"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"del.txt":LINES("d",5),"keep.txt":"keep\n"})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    os.remove(os.path.join(W,"del.txt"))
    open(os.path.join(P,"del.txt"),"w").write(LINES("d",5).replace("d3\n","d3-user\n"))
    commit_in_wt(P,"user edits deleted file")
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["rc"]=rc; info["out"]=out
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["rc"]=p.returncode; info["stdout"]=p.stdout.strip(); info["stderr"]=p.stderr.strip()
    info["state"]=state(P); record(name,method,info)

# 8. revert relationship: after merge, reverse transplant end->start
name="8-revert-relationship"
b=scenario(name)
for method in ("A-merge-tree","B-git-merge"):
    root=os.path.join(b,method); P=os.path.join(root,"repo"); W=os.path.join(root,"wt")
    init_repo(P, {"a.txt":"a1\n"})
    S=take(P,"refs/shepherd/tasks/1/start")["commit"]
    worktree_add(P,W,"thread/1",S)
    open(os.path.join(W,"a.txt"),"w").write("a1-agent\n")
    T=end_snapshot(W,1)
    info={}
    if method.startswith("A"):
        rc,out=transplant(P,S,T); info["merge"]={"rc":rc,"out":out}
    else:
        update_branch(W,"thread/1",T); p=merge_branch(P,"thread/1"); info["merge"]={"rc":p.returncode,"stdout":p.stdout.strip(),"stderr":p.stderr.strip()}
    info["state_after_merge"]=state(P)
    rc,out=transplant(P,T,S)
    info["reverse_transplant"]={"rc":rc,"out":out}
    info["state_after_reverse"]=state(P)
    record(name,method,info)

with open(os.path.join(os.environ.get("TMPDIR", "/tmp"), "shepherd-probe-C.json"),"w") as f:
    json.dump(results,f,indent=2,ensure_ascii=False)
print("\nDONE")
```

Run: `PROBE="$TMPDIR/probe" python3 "$TMPDIR/c.py"`.

### `d.py` (B4/D build and untracked-file costs)

```python
import os, shutil, subprocess, json, time, glob

ROOT=os.path.join(os.environ.get("TMPDIR", "/tmp"), "shepherd-probe-D")
if os.path.exists(ROOT): shutil.rmtree(ROOT)
os.makedirs(ROOT)
GO=os.environ.get("GO","go")
NPM="npm"; NODE="node"

def run(cmd, cwd, env=None, check=False, timeout=120):
    e=dict(os.environ); e["PATH"]=os.path.dirname(GO)+":"+e.get("PATH","")
    if env: e.update(env)
    t=time.perf_counter()
    p=subprocess.run(cmd,cwd=cwd,env=e,text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout)
    dt=time.perf_counter()-t
    if check and p.returncode!=0:
        raise RuntimeError(f"{cmd} rc={p.returncode} out={p.stdout[-500:]} err={p.stderr[-500:]}")
    return {"cmd":" ".join(cmd),"cwd":cwd,"rc":p.returncode,"sec":round(dt,3),"stdout":p.stdout[-800:],"stderr":p.stderr[-800:]}

def git(cwd,*args,check=False):
    return run(["git","-c","user.email=t@example.com","-c","user.name=T",*args], cwd, check=check)

def dir_size(p):
    total=0; files=0
    for root,ds,fs in os.walk(p):
        for f in fs:
            fp=os.path.join(root,f)
            try: total+=os.path.getsize(fp); files+=1
            except OSError: pass
    return total, files

out={}

# --- build fixture project ---
P=os.path.join(ROOT,"fixture","project")
os.makedirs(P)
git(P,"init","-q","-b","main",check=True)
open(os.path.join(P,".gitignore"),"w").write("node_modules/\n.env\n.build/\n")
open(os.path.join(P,".env"),"w").write("APP_MODE=dev\nSECRET=0123456789\n"*20)
open(os.path.join(P,"go.mod"),"w").write("module example.com/fixture\n\ngo 1.25.0\n")
open(os.path.join(P,"main.go"),"w").write('package main\nimport ("fmt";"net/http";"encoding/json")\nfunc main(){b,_:=json.Marshal(map[string]string{"ok":"yes"});fmt.Println(string(b));_ = http.StatusOK}\n')
open(os.path.join(P,"package.json"),"w").write(json.dumps({"name":"fixture","version":"1.0.0","private":True,"scripts":{"build":"node build.js"},"dependencies":{"is-number":"7.0.0"}},indent=2)+"\n")
open(os.path.join(P,"build.js"),"w").write("const isNumber=require('is-number'); console.log('build ok', isNumber(5));\n")
git(P,"add","-A",check=True); git(P,"commit","-qm","base",check=True)
# produce package-lock and node_modules in project
out["npm_install_project"]=run([NPM,"install","--no-audit","--no-fund","--ignore-scripts"],P,check=True)
# vendor/build node_modules fixture: expand to a realistic-ish count (copy installed packages tree)
nm=os.path.join(P,"node_modules")
base_size, base_files=dir_size(nm)
# add synthetic packages to make copy cost visible
for i in range(80):
    d=os.path.join(nm,f"synthetic-{i:03d}","lib")
    os.makedirs(d,exist_ok=True)
    for j in range(12):
        with open(os.path.join(d,f"mod{j}.js"),"w") as f:
            f.write(("module.exports = %d;\n"%j) + "// padding padding padding padding padding padding padding padding\n"*30)
out["node_modules_size_bytes_files"]=dir_size(nm)
out["dotenv_bytes"]=os.path.getsize(os.path.join(P,".env"))

# commit nothing from node_modules; create snapshot at clean HEAD
PROBE=os.environ.get("PROBE", os.path.join(os.environ.get("TMPDIR", "/tmp"), "probe"))
p=subprocess.run([PROBE,"take",P,"refs/shepherd/tasks/1/start"],capture_output=True,text=True,check=True)
S=json.loads(p.stdout)["commit"]

loc_results={}
for label, wtpath in [
    ("config-dir", os.path.join(ROOT,"configdir","worktrees","project","thread-1")),
    ("beside-project", os.path.join(ROOT,"fixture","project.worktrees","thread-1")),
]:
    os.makedirs(os.path.dirname(wtpath),exist_ok=True)
    r={}
    r["worktree_add"]=git(P,"worktree","add","-q","-b","wt-"+label,wtpath,S,check=True)
    r["path"]=wtpath
    r["path_len"]=len(wtpath)
    r["has_env_before"]=os.path.exists(os.path.join(wtpath,".env"))
    r["has_node_modules_before"]=os.path.exists(os.path.join(wtpath,"node_modules"))
    # .env copy
    r["copy_env"]=run(["cp",os.path.join(P,".env"),os.path.join(wtpath,".env")],wtpath,check=True)
    # node_modules copy
    r["copy_node_modules"]=run(["cp","-a",nm,os.path.join(wtpath,"node_modules")],wtpath,check=True)
    r["node_modules_size_after_copy"]=dir_size(os.path.join(wtpath,"node_modules"))
    # remove copied node_modules, try symlink
    shutil.rmtree(os.path.join(wtpath,"node_modules"))
    r["symlink_node_modules"]=run(["ln","-s",nm,os.path.join(wtpath,"node_modules")],wtpath,check=True)
    r["node_build_with_symlink"]=run([NPM,"run","build","--silent"],wtpath,check=True)
    # remove symlink, npm ci reinstall
    os.remove(os.path.join(wtpath,"node_modules"))
    r["npm_ci_reinstall"]=run([NPM,"ci","--no-audit","--no-fund","--ignore-scripts"],wtpath,timeout=180)
    if r["npm_ci_reinstall"]["rc"]==0:
        r["node_modules_size_after_ci"]=dir_size(os.path.join(wtpath,"node_modules"))
        r["node_build_after_ci"]=run([NPM,"run","build","--silent"],wtpath,check=True)
    # Go build: shared GOCACHE (default), empty GOCACHE, shared after project build
    r["go_env_gocache"]=run([GO,"env","GOCACHE"],wtpath,check=True)["stdout"].strip()
    r["go_build_shared_cache"]=run([GO,"build","-o",os.path.join(wtpath,".build","app"),"."],wtpath,check=True)
    cold=os.path.join(ROOT,"gocache-cold-"+label)
    r["go_build_empty_cache"]=run([GO,"build","-o",os.path.join(wtpath,".build","app"),"."],wtpath,env={"GOCACHE":cold},check=True)
    r["go_build_empty_cache_second"]=run([GO,"build","-o",os.path.join(wtpath,".build","app"),"."],wtpath,env={"GOCACHE":cold},check=True)
    # another worktree sharing the same cold cache: measure
    wt2=wtpath+"-2"
    git(P,"worktree","add","-q","-b","wt2-"+label,wt2,S,check=True)
    open(os.path.join(wt2,"main.go"),"a").write("\n// touch\n")
    r["go_build_other_worktree_same_cache"]=run([GO,"build","-o",os.path.join(wt2,".build","app"),"."],wt2,env={"GOCACHE":cold},check=True)
    loc_results[label]=r

out["locations"]=loc_results
# project itself: build with cold cache
coldp=os.path.join(ROOT,"gocache-cold-project")
out["project_go_build_empty_cache"]=run([GO,"build","-o",os.path.join(ROOT,"projapp"),"."],P,env={"GOCACHE":coldp},check=True)
open(os.path.join(P,"main.go"),"a").write("\n// touch\n")
out["project_go_build_other_dir_same_cache"]=run([GO,"build","-o",os.path.join(ROOT,"projapp2"),"."],P,env={"GOCACHE":coldp},check=True)

# D copy measurements explicitly (node_modules copy in two ways on fresh dest)
tmp=os.path.join(ROOT,"copybench")
os.makedirs(tmp)
out["copy_node_modules_bench"]=run(["cp","-a",nm,os.path.join(tmp,"node_modules")],tmp,check=True)
shutil.rmtree(os.path.join(tmp,"node_modules"))
out["rsync_or_cp_reflink_note"]="not measured (cp -a only)"
out["symlink_bench"]=run(["ln","-s",nm,os.path.join(tmp,"node_modules")],tmp,check=True)

open(os.path.join(os.environ.get("TMPDIR", "/tmp"), "shepherd-probe-D.json"),"w").write(json.dumps(out,indent=2))
print(json.dumps(out,indent=2))
```

Run with Go 1.25 in `PATH`: `PROBE="$TMPDIR/probe" python3 "$TMPDIR/d.py"`.

### `session-claude.sh` (A1-A2)

```bash
#!/usr/bin/env bash
set -u
ROOT="${TMPDIR:-/tmp}/shepherd-probe-A-claude"; rm -rf "$ROOT"; mkdir -p "$ROOT"
git init -q "$ROOT/repo"; cd "$ROOT/repo"; git config user.email t@example.com; git config user.name T
echo hi > f.txt; git add f.txt; git commit -qm init
git worktree add -q -b wt1 "$ROOT/wt" HEAD
SID=$(python3 -c 'import uuid;print(uuid.uuid4())')
ENC=$(printf '%s' "$ROOT/repo" | sed 's#/#-#g')
echo "== create in X =="; cd "$ROOT/repo"
timeout 25 claude -p --session-id "$SID" --model haiku "My secret word is PINEAPPLE. Reply OK." 2>&1 | head -2
echo "session file: $(find ~/.claude/projects/"$ENC" -maxdepth 1 -name "$SID.jsonl" -printf '%h/%f %s bytes\n')"
echo "== Y: resume nonexistent =="; cd "$ROOT/wt"
timeout 25 claude --resume 00000000-0000-0000-0000-000000000000 -p --model haiku "hi" 2>&1 | head -2
echo "== Y: resume existing SID =="; cd "$ROOT/wt"
timeout 25 claude --resume "$SID" -p --model haiku "What is my secret word?" 2>&1 | head -2
python3 - "$SID" "$ENC" <<'PY'
import json,glob,os,sys
sid,enc=sys.argv[1],sys.argv[2]
f=os.path.expanduser(f'~/.claude/projects/{enc}/{sid}.jsonl')
rows=[json.loads(l) for l in open(f) if l.strip()]
print('file dir=', os.path.basename(os.path.dirname(f)), 'size=', os.path.getsize(f), 'cwds=', sorted({r.get('cwd') for r in rows if r.get('cwd')}))
PY
echo "== delete and recreate Y at same path =="; cd "$ROOT/repo"; git worktree remove "$ROOT/wt"; git worktree add -q -b wt2 "$ROOT/wt" HEAD
cd "$ROOT/wt"; timeout 25 claude --resume "$SID" -p --model haiku "What is my secret word?" 2>&1 | head -2
python3 - "$SID" "$ENC" <<'PY'
import json,glob,os,sys
sid,enc=sys.argv[1],sys.argv[2]
f=os.path.expanduser(f'~/.claude/projects/{enc}/{sid}.jsonl')
rows=[json.loads(l) for l in open(f) if l.strip()]
print('after recreate: dir=', os.path.basename(os.path.dirname(f)), 'size=', os.path.getsize(f), 'cwds=', sorted({r.get('cwd') for r in rows if r.get('cwd')}))
PY
echo "== --continue in fresh worktree Y2 =="; cd "$ROOT/repo"; git worktree add -q -b wt3 "$ROOT/wt2" HEAD
ls ~/.claude/projects/ | grep -F -- "$(printf '%s' "$ROOT" | sed 's#/#-#g')" || true
cd "$ROOT/wt2"; timeout 25 claude --continue -p --model haiku "hi" 2>&1 | head -2
ls ~/.claude/projects/ | grep -F -- "$(printf '%s' "$ROOT" | sed 's#/#-#g')" || true
```

### `session-opencode.sh` (A3 OpenCode)

```bash
#!/usr/bin/env bash
set -u
ROOT="${TMPDIR:-/tmp}/shepherd-probe-A-opencode"; rm -rf "$ROOT"; mkdir -p "$ROOT"
git init -q "$ROOT/repo"; cd "$ROOT/repo"; git config user.email t@example.com; git config user.name T
echo hi > f.txt; git add f.txt; git commit -qm init
git worktree add -q -b wt1 "$ROOT/wt" HEAD
ask() { # dir session_id timeout prompt
  local dir="$1" sid="$2" to="$3" msg="$4"; local start; start=$(python3 -c 'import time;print(int(time.time()*1000))')
  (cd "$dir" && timeout -k 2 "$to" opencode run --format json -s "$sid" "$msg" > "$ROOT/out.jsonl" 2> "$ROOT/out.err"); local rc=$?
  python3 - "$sid" "$start" "$ROOT/out.jsonl" "$rc" <<'PY'
import json,sys,sqlite3,os
sid,start,outf,rc=sys.argv[1],int(sys.argv[2]),sys.argv[3],sys.argv[4]
texts=[]
for l in open(outf):
    try:o=json.loads(l)
    except:continue
    if o.get('type')=='text': texts.append(o.get('part',{}).get('text',''))
db=os.path.expanduser('~/.local/share/opencode/opencode.db')
c=sqlite3.connect(db)
dbt=[]
for (data,) in c.execute('select data from part where session_id=? order by time_created',(sid,)):
    p=json.loads(data)
    if p.get('type')=='text': dbt.append(p.get('text'))
print('rc=',rc,'stdout_text=',texts[-1:] if texts else [],'db_last_text=',dbt[-1:] if dbt else [])
PY
}
(cd "$ROOT/wt" && timeout 60 opencode run --format json "Remember the codeword BLUEBERRY. Reply with READY only." > "$ROOT/create.jsonl")
SID=$(python3 -c 'import json,sys
for l in open(sys.argv[1]):
    try:o=json.loads(l)
    except:continue
    if o.get("sessionID"): print(o["sessionID"]); break' "$ROOT/create.jsonl")
echo "SID=$SID"
echo "== resume in Y (same path) =="; ask "$ROOT/wt" "$SID" 30 "What is the codeword? Reply with one word."
echo "== delete and recreate Y same path =="; cd "$ROOT/repo"; git worktree remove "$ROOT/wt"; git worktree add -q -b wt2 "$ROOT/wt" HEAD
echo "== resume in recreated Y =="; ask "$ROOT/wt" "$SID" 30 "What is the codeword? Reply with one word."
echo "== resume Y session in X (different cwd; expected timeout/hang) =="; ask "$ROOT/repo" "$SID" 45 "What is the codeword? Reply with one word."
python3 - "$SID" <<'PY'
import sqlite3,sys,os,json
c=sqlite3.connect(os.path.expanduser('~/.local/share/opencode/opencode.db')); c.row_factory=sqlite3.Row
r=c.execute('select id,project_id,workspace_id,directory,path,title from session where id=?',(sys.argv[1],)).fetchone()
print('session.directory=',r['directory'],'project.worktree=',c.execute('select worktree from project where id=?',(r['project_id'],)).fetchone()[0])
print('projects for directories:', [dict(x) for x in c.execute('select directory,strategy from project_directory where project_id=?',(r['project_id'],))])
PY
```

---

## Decision impact

Nothing measured here contradicts the four confirmed decisions or requires
changing the parent design. The findings add three implementation rules:
(1) keep a thread's worktree path fixed and start a new session if its
execution directory changes between parallel 1 and 2+; (2) use
`checkpoint.Take` snapshot commits as worktree starts (including prefix and
edge cases above); (3) merge with the merge-tree + apply method, serialized
per repository, and keep `taskrevert` in mind when choosing `CheckpointDir`.
