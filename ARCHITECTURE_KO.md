# 아키텍처

> 영문 버전: [ARCHITECTURE.md](ARCHITECTURE.md)

## 설계 원칙

1. **모든 AI 상호작용은 CLI 서브프로세스를 통해 수행** — 직접 API 호출 없음, API 키 관리 불필요
2. **데몬이 모든 비즈니스 로직을 소유** — CLI, Web UI, MCP는 순수 프레젠테이션 계층
3. **양은 공유 풀** — 양마다 프로바이더와 선택적 모델이 있고, 모든 작업은 조건에 맞는 쉬는 양이 실행
4. **대화(thread)가 일의 단위** — 프로젝트 작업은 모두 대화 하나에 속하고, 병렬 수 2 이상인 프로젝트는 각 대화를 자기 git worktree에서 실행하고 성공한 실행을 프로젝트 폴더로 자동 병합
5. **단일 바이너리 배포** — Web UI를 `go:embed`로 내장

## 시스템 개요

```
┌─────────────────────────────────────────────────────────────┐
│                     Shepherd 데몬                             │
│                    (shepherd serve)                           │
│                                                              │
│  ┌──────────┐  ┌───────────┐  ┌──────────┐  ┌───────────┐ │
│  │  Fiber   │  │   큐      │  │   인증   │  │ 스케줄러  │ │
│  │ REST API │  │  프로세서  │  │ JWT+     │  │ Cron/     │ │
│  │ + SSE    │  │           │  │ bcrypt   │  │ Interval  │ │
│  └────┬─────┘  └─────┬─────┘  └──────────┘  └───────────┘ │
│       │              │                                       │
│  ┌────┴──────────────┴──────┐                               │
│  │      SSE 이벤트 허브       │                               │
│  │   (실시간 브로드캐스트)     │                               │
│  └────┬──────────────┬──────┘                               │
│       │              │                                       │
│  ┌────┴────┐   ┌─────┴──────┐   ┌───────────┐             │
│  │  워커   │   │  SQLite    │   │   스킬    │             │
│  │  관리자  │   │ (Ent ORM)  │   │   엔진   │             │
│  └─────────┘   └────────────┘   └───────────┘             │
└──────┬──────────────┬──────────────┬────────────────────────┘
       │              │              │
┌──────┴──┐   ┌──────┴──────┐  ┌───┴────────┐
│  Svelte │   │ 인터랙티브  │  │    MCP     │
│  WebUI  │   │  CLI 클라이언트 │  │   서버     │
│(브라우저)│   │  (터미널)   │  │  (stdio)   │
└─────────┘   └─────────────┘  └────────────┘
```

큐 프로세서는 `internal/assign`(프로바이더·모델 결정과 쉬는 양 고르기)으로 각 작업을 배정한다. 병렬 수 2 이상인 프로젝트는 모든 대화를 `internal/worktree`가 관리하는 git worktree에서 실행하고, `internal/checkpoint`로 스냅숏을 찍고 병합한다.

## 데이터 흐름

### 작업 실행

```
1. 작업 제출
   ├── CLI:   shepherd "로그인 기능 추가" → POST /api/embedded/run (cwd에서 임베디드 실행)
   ├── WebUI: POST /api/tasks (프로젝트 화면) 또는 POST /api/shepherd/tasks (목자 콘솔)
   ├── MCP:   task_start 도구 호출
   └── 이슈 실행과 스케줄도 같은 큐로 작업을 만든다

2. 대화 결정 (internal/queue/thread.go, 모든 경로가 같은 방식)
   ├── 지정된 thread_id는 그 대화에 참여 — 닫힌 대화나 다른 프로젝트의
   │   대화면 거부
   ├── 이슈 작업은 이슈의 대화, 스케줄 작업은 스케줄의 대화
   ├── 그 외 작업은 프로젝트의 기본 대화 (처음 쓸 때 생성)
   └── 재시도, 재시작, 핸드오프 후속은 원본 작업의 대화에 남는다

3. 큐 프로세서 디스패치
   ├── 대기 작업을 우선순위, 그 다음 오래된 순서로 가져옴
   ├── 프로바이더·모델 결정 (작업 → 이슈 → 프로젝트 기본값 → 전역
   │   기본값, 먼저 정해진 값이 이김; internal/assign)
   ├── 그 프로바이더의 쉬는 양 고르기 (internal/assign; 작업의 대화에서
   │   직전 작업을 실행한 양을 선호)
   └── 작업마다 검사: 대화당 최대 1개, 프로젝트당 최대 병렬 수, 충돌 중인
       대화는 디스패치하지 않음, max_concurrent_tasks와 concurrency_limits 준수

4. worktree 준비 (병렬 수 2 이상 프로젝트만; internal/queue/worktree.go)
   ├── 새 대화: 프로젝트 폴더 스냅숏(미커밋 변경 포함)에서 worktree를 만들고
   │   프로젝트의 worktree_setup 단계를 실행
   └── 기존 worktree: 폴더와 Sync; Sync 충돌이면 대화를 충돌로 두고
       실행은 시작하지 않음

5. 워커 실행
   ├── 병렬 프로젝트는 대화의 worktree에서, 병렬 수 1은 프로젝트 폴더에서
   │   실행 (SHEPHERD_SLOT 등 신원 환경 변수 참고: 작업 환경 변수 절)
   ├── Claude Code CLI: claude --print --resume <session_id> -p <prompt>
   ├── 또는 OpenCode CLI: opencode --resume <session_id> -p <prompt>
   └── 출력이 SSE로 실시간 스트리밍 (모든 작업 이벤트에 task_id, thread_id)

6. 결과 기록
   ├── 시작·끝 ref에 체크포인트 스냅숏; 병렬 실행은 worktree를, 직렬 실행은
   │   프로젝트 폴더를 스냅숏
   ├── 작업 상태: running → completed/failed; 요약, 수정된 파일, 에러
   └── 세션 ID를 작업의 대화에 보존 (대화 연속성)

7. 병합 (병렬 수 2 이상 프로젝트만; internal/worktree Merge)
   ├── 성공: worktree를 프로젝트 폴더 스냅숏에 3-way merge-tree로 병합해
   │   폴더에 적용 (HEAD, 브랜치, index는 불변); 대화는 merged,
   │   merge-pre/merge-post ref 기록
   ├── 충돌: 폴더는 그대로, 대화는 충돌 파일 목록과 함께 conflict,
   │   확인 필요 항목 생성; 사용자는 해결/병합/버리기로 결정 (대화 절)
   └── 실패·중지: 병합하지 않음; 변경이 worktree에 남은 동안 대화는 pending
```

### 배정 규칙 (`internal/assign`)

`internal/assign`은 큐 프로세서와 다른 호출자가 함께 쓰는 순수 규칙이다.
표준 라이브러리만 import한다.

**프로바이더·모델 결정**(`Resolve`)은 네 단계 — 작업, 이슈, 프로젝트 기본값,
전역 기본값 — 를 순서대로 확인하고, 값을 정한 첫 단계에서 프로바이더를 가져
온다. 모델은 그 단계나 그보다 높은 단계에서 가져온다. 프로바이더가 정해진
단계 아래 단계의 모델은 다른 프로바이더 것일 수 있으므로 무시한다.

**저장하는 선호값**(`Pref.Apply`): 프로젝트, 이슈, 양은 프로바이더와 모델을
저장하고, 모델은 그 모델을 고른 프로바이더에서만 뜻이 있다. 쓰는 쪽은 모두
변경을 `Pref.Apply`에 통과시켜 둘을 함께 둔다. 다른 프로바이더로 바꾸면 같은
변경이 모델을 지정하지 않는 한 모델을 비우고, 프로바이더가 없는 자리에 모델을
저장하면 그 단계가 그때 따르는 프로바이더(프로젝트 기본값, 그 다음 전역
기본값)를 함께 저장한다. `auto`와 `claude`는 한 프로바이더로 본다. 재시도는
작업이 스스로 프로바이더를 지정한 경우가 아니면 실패한 실행의 모델을 복사하지
않고 이 단계들에서 다시 배정받는다. 이 규칙이 들어온 뒤 첫 기동에서
`db.RepairStoredModels`가 다른 프로바이더 아래 남은 embedded 엔드포인트 ID를
비우고, 프로바이더 없는 모델에 지금 따르는 프로바이더를 저장한다.
`PRAGMA user_version`으로 데이터베이스마다 한 번만 실행한다.

**양 고르기**(`Pick`):

- 양이 지정된 작업(`sheep_name`)은 그 양만 후보이다. 없으면 `PinnedMissing`,
  바쁘면 `PinnedBusy`, 쉬지만 프로바이더가 다르면 `NoSheepForProvider`.
  Pick은 다른 양으로 대체하지 않는다.
- 지정되지 않은 작업은 프로바이더가 맞는 쉬는 양 중 고른다. 작업에 모델이
  지정되면 후보 양은 같은 모델이거나 모델이 비어 있어야 한다(일반양).
- 동률이면 호출자의 힌트(직전에 프로젝트의 이전 작업을 실행한 양), 그 다음
  모델 정확히 일치, 그 다음 가장 오래쉼, 그 다음 이름순이다.
- 그 프로바이더의 양이 하나도 없으면 작업은 프로바이더 이름을 적은 이유로
  실패한다. 그 프로바이더의 양은 있지만 바쁘면 작업은 대기한다.

### 임베디드 직접 실행 (CLI)

`shepherd`와 `shepherd "..."`는 위 2~3단계를 건너뛰는 지름길을 사용합니다.
CLI가 `{project_path: cwd, prompt}`를 `POST /api/embedded/run`으로 보내면,
데몬이 이미 배선된 임베디드 executor를 해당 디렉토리에서 실행하고 출력을
요청 단위 SSE로 돌려줍니다(전역 `/api/events` 허브를 거치지 않습니다).
프로젝트 등록, 양 할당, 큐 작업이 관여하지 않습니다.

### 인증 흐름

```
POST /api/auth/login {username, password}
  → config의 해시와 bcrypt 검증
  → JWT 액세스 토큰 (24시간) + 리프레시 토큰 (7일) 발급
  → 클라이언트가 토큰 저장, 매 요청마다 Bearer 헤더 전송

AuthMiddleware:
  → Authorization 헤더에서 Bearer 토큰 추출
  → JWT 서명 및 만료 검증
  → JWT 시크릿이 비어있으면 거부 (보안: 익명 접근 차단)
```

## 패키지 구조

```
cmd/shepherd/
└── main.go              # CLI 진입점 (~2000줄)
                         # 모든 Cobra 명령어 정의

ent/
└── schema/              # 데이터베이스 엔티티
    ├── sheep.go         # id, name, status, provider, model
    ├── thread.go        # id, title, kind, status, 세션(id, provider, dir), merge_state, project_id
    ├── project.go       # id, name, path, description, default_provider, default_model
    ├── task.go          # id, prompt, status, summary, files_modified, error
    ├── skill.go         # id, name, content, tags, project_id (nullable)
    └── schedule.go      # id, type, expression, prompt, enabled, project_id

internal/
├── agent/               # AI 프로바이더 추상화
│   ├── provider.go      # AgentProvider 인터페이스
│   ├── claude.go        # Claude Code CLI 래퍼
│   ├── opencode.go      # OpenCode CLI 래퍼
│   └── router.go        # 프롬프트 분석 기반 자동 선택 로직
│
├── assign/              # 프로바이더·모델 결정과 쉬는 양 고르기 (순수 함수)
│   └── assign.go        # Resolve, Pick, Pref.Apply, Requirement, Choice
│
├── browser/             # 브라우저 자동화 (Rod)
│   ├── manager.go       # 브라우저 생명주기 (실행, 연결, 종료)
│   ├── session.go       # 양별 세션 관리, 멀티 페이지
│   └── actions.go       # 20+ 액션 (클릭, 입력, 스크린샷 등)
│
├── checkpoint/          # 숨은 git ref로 작업 트리 스냅샷
│   ├── checkpoint.go    # Probe, Take, Changes, Transplant, 작업 ref
│   └── gitversion.go    # CheckGitVersion (MergeTree에 필요한 git 2.40 이상)
│
├── config/              # Viper 기반 YAML 설정
│   └── config.go        # 기본값, 로드, get/set, 파일 경로
│
├── daemon/              # 데몬 프로세스 관리
│   └── daemon.go        # PID 파일, 시그널 처리, 시작/중지/상태
│
├── db/                  # SQLite 데이터베이스
│   └── db.go            # Ent 클라이언트 초기화
│
├── i18n/                # 다국어 지원
│   └── i18n.go          # Messages 구조체 (ko/en), T() 접근자
│
├── manager/             # 작업 분석 및 라우팅
│   └── manager.go       # Claude CLI 기반 의도 분석 (JSON 스키마)
│
├── mcp/                 # MCP 서버 (JSON-RPC 2.0, stdio)
│   └── server.go        # 도구 등록, 요청 처리
│
├── names/               # 양 이름 관리
│   └── names.go         # 기본 이름 풀 + 커스텀 이름 CRUD
│
├── project/             # 프로젝트 관리
│   └── project.go       # 추가, 삭제, 목록, 기본 프로바이더·모델
│
├── queue/               # 작업 생명주기
│   ├── queue.go         # 생성, 처리, 완료, 실패, 목록
│   ├── processor.go     # 디스패치 루프: 유휴 양 고르기, 동시성 제한, 체크포인트, rate limit 재시도
│   ├── thread.go        # 작업이 들어갈 대화 정하기(기본/이슈/스케줄/세션)와 대화 변경 이벤트
│   ├── worktree.go      # 대화별 병합 상태 기계(none/pending/merged/conflict), 실행 뒤 sync·merge
│   ├── conflict.go      # 충돌 해결: 충돌 파일 목록, 우선순위 해결 작업, 해결 병합
│   └── worktree_prune.go # 대화 worktree와 고아 shepherd 브랜치의 보존 기간 기반 정리
│
├── scheduler/           # 예약 작업 실행
│   └── scheduler.go     # Cron 파서, 인터벌 타이머, 자동 작업 생성
│
├── server/              # HTTP 서버 (Fiber)
│   ├── server.go        # 앱 초기화, 라우트 등록, 미들웨어
│   ├── auth.go          # JWT 발급/검증, bcrypt, 로그인/갱신
│   ├── middleware.go     # 인증 미들웨어, CORS
│   ├── sse.go           # SSE 이벤트 허브 (전체 클라이언트 브로드캐스트)
│   ├── handlers_sheep.go
│   ├── handlers_project.go
│   ├── handlers_task.go
│   ├── handlers_system.go
│   ├── handlers_git.go       # 읽기 전용 git 연산
│   ├── handlers_docs.go      # 프로젝트 마크다운 뷰어
│   ├── handlers_skill.go
│   ├── handlers_schedule.go
│   └── handlers_upload.go
│
├── skill/               # 스킬 시스템
│   └── skill.go         # CRUD, 번들 스킬, import/export
│
├── worker/              # 양 실행
│   ├── worker.go        # CRUD, 상태 관리
│   └── interactive.go   # CLI 서브프로세스 실행, 출력 파싱
│
└── worktree/            # 관리 루트 아래 대화별 git worktree
    ├── worktree.go      # Manager, Ensure, List, Remove, Supported
    ├── cleanup.go       # ManagerForProject, Branches, 고아 변경 확인
    └── merge.go         # Merge, Sync, Result

web/                     # Svelte SPA (순수 JavaScript, TypeScript 미사용)
├── src/
│   ├── lib/
│   │   ├── api.js       # REST 클라이언트 (Bearer 토큰 자동 첨부)
│   │   ├── sse.js       # SSE 연결 (자동 재연결)
│   │   └── stores.js    # Svelte 스토어 (인증, 양, 작업 등)
│   └── routes/          # SvelteKit 파일 기반 라우팅
│       ├── +page.svelte           # 대시보드
│       ├── login/+page.svelte     # 로그인
│       ├── sheep/+page.svelte     # 양 관리
│       ├── projects/+page.svelte  # 프로젝트 목록
│       ├── projects/[name]/       # 프로젝트 상세 (git, docs, 스케줄)
│       ├── tasks/+page.svelte     # 작업 목록
│       ├── tasks/[id]/            # 작업 상세
│       ├── schedules/+page.svelte # 스케줄 관리
│       ├── skills/+page.svelte    # 스킬 관리
│       └── settings/+page.svelte  # 설정
└── build/               # 프로덕션 빌드 → go:embed로 내장
```

## 작업 체크포인트

`internal/checkpoint`는 git 플러밍만으로 프로젝트 작업 트리를 스냅샷합니다. `internal/procutil`과 표준 라이브러리만 import하고 `ent`, `queue`, `server`는 import하지 않으므로, 큐와 API가 순환 의존 없이 함께 사용할 수 있습니다.

- **Ref 구조**: `refs/shepherd/tasks/<id>/start`, `end`, `pre-revert`, `reverted`, `merge-pre`, `merge-post`. 이 prefix만 조회·삭제하므로 호출 버그가 사용자의 브랜치나 태그를 건드릴 수 없습니다.
- **임시 인덱스**: 스냅샷마다 실제 인덱스를 mtime을 보존해 복사한 뒤 git 공통 디렉터리 아래 `shepherd-ckpt-index-<랜덤>`을 만들고 `GIT_INDEX_FILE`로 `git add -A`를 실행합니다. 사용자의 실제 인덱스는 바뀌지 않으며, 임시 인덱스와 lock 파일은 성공·실패 모두에서 지웁니다. 커밋이 없는 저장소에서는 부모 없는 스냅샷 커밋을 만듭니다.
- **Windows의 `nul` 파일**: Git for Windows는 이름이 `nul`인 파일을 추가하지도 지우지도 못합니다. Git Bash는 `cmd 2>nul`을 실행할 때, 그리고 `/dev/null`을 Node 프로그램의 인자로 넘길 때 이 파일을 만듭니다. 임베디드 셸 도구와 준비 단계의 `run`은 이런 리다이렉션을 `/dev/null`로 바꾸고(`internal/embedded`의 `rewriteNulRedirects`), Windows에서는 셸을 쓰는 모든 프로바이더의 프롬프트에 짧은 안내가 들어갑니다. 그래도 실행 중에 생긴 파일은 `worktree.RemoveNulFiles`가 종료 스냅샷 전에 지웁니다. 이전부터 있던 `nul` 때문에 `git add -A`가 실패하면 스냅샷은 그 파일을 빼고 한 번 더 시도합니다.
- **크기 제한**: 추적되지 않은 파일 20,000개, 파일 하나 50MB, 합계 200MB. 제한을 넘으면 `ErrTooLarge`를 돌려주고 ref를 만들지 않습니다. 큰 파일만 빼고 찍으면 시작과 종료 스냅샷의 대상이 달라져 가짜 추가·삭제가 생기기 때문입니다.
- **Diff와 복원**: diff에는 항상 `--no-color --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/`를 붙여 사용자 git 설정이 파싱을 깨지 않게 합니다. 복원은 `git merge-tree --write-tree --merge-base`로 3-way 병합하고 `git apply`(`--index` 없이)로 적용해 사용자의 인덱스를 건드리지 않습니다. `--merge-base`는 git 2.40부터 있으므로, `MergeTree`는 더 오래된 git에 "git 2.40 or newer is required (found …)"로 답합니다(`CheckGitVersion`). 충돌이면 파일 목록을 돌려주고 작업 트리는 바꾸지 않습니다.
- **worktree 작업**: 병렬 수 2 이상 프로젝트의 작업은 대화별 worktree 안에서 체크포인트를 찍고, 스냅샷 커밋과 ref는 저장소의 공통 git 디렉터리에 있습니다. worktree가 지워진 뒤에는 변경 보기가 프로젝트 폴더에서 스냅샷을 읽고, 하위 폴더 프로젝트의 경로 접두사도 worktree와 프로젝트 폴더에서 같게 나옵니다. 병렬 수 1 작업은 예전처럼 프로젝트 폴더에서 체크포인트를 찍습니다. 저장소 묶음(병렬 수 1의 프로젝트 폴더, 병렬 수 2 이상의 대화 묶음 폴더)은 `Classify`가 준 저장소 목록마다 같은 이름의 작업 ref로 스냅숏을 찍고, 작업 행의 `repository_snapshots`에 저장소별 커밋을 저장하며 기존 단일 저장소 컬럼은 비운 채 그대로 둡니다. 한 저장소의 스냅숏 실패는 묶음 전체를 건너뛰고 `checkpoint_error`와 로그에 저장소 이름을 넣으며 부분 ref를 남기지 않습니다. 두 묶음 저장소가 같은 저장소의 작업 트리이면 공유 작업 ref를 덮어쓰지 않도록 체크포인트를 건너뛰고 `checkpoint_error`와 로그에 두 폴더 이름을 넣습니다. 작업 중 새로 생긴 저장소는 그 작업 스냅숏에 넣지 않고, 종료 스냅숏 전에 사라진 저장소는 이름을 넣어 종료 스냅숏을 실패시킵니다. `repository_snapshots`에는 저장소별 시작·끝 tree와 HEAD도 저장합니다. 저장소 폴더가 없어졌거나 연결 worktree의 git 디렉터리가 사라졌을 때, 시작과 끝 tree 및 HEAD가 같으면 변경 보기에서 건너뛰고 그렇지 않으면 남은 저장소의 파일과 함께 `repositories_missing`에 이름을 넣습니다. tree 메타데이터가 없는 옛 기록은 없어진 저장소로 취급합니다. CLI `task diff`(stderr), `task detail`, MCP `get_task_detail`, 매니저 검토 요약은 모두 `repositories_missing`을 알립니다. `GET /api/tasks/:id/changes`는 묶음일 때 파일 경로를 프로젝트 폴더 기준(`api/src/a.go`)으로 합치고 `repositories`(name, start, end, head_start, head_end, commits_during_task)를 더하며, 저장소별 패치에 접두사를 붙여 프로젝트 폴더에서 적용되는 하나의 패치로 합칩니다. `GET /api/tasks/:id/changes/patch`는 남은 저장소의 패치(남은 변경이 없으면 빈 본문)로 200을 돌려주고, 없어진 저장소 이름은 `/changes`의 `repositories_missing`에 있습니다.
- **병합 기록**: worktree 작업의 병합이 프로젝트 폴더에 적용되면 프로세서가 프로젝트 폴더의 병합 전후 스냅숏을 `merge-pre`, `merge-post` ref로 남기고 작업 행에 `merged_at`, `merge_pre`, `merge_post`를 저장합니다. 묶음 병합은 `Result.Repositories`의 저장소별 Pre/Post 스냅숏을 `repository_snapshots`에 저장하고 각 프로젝트 저장소에 병합 ref를 남깁니다. 작업 응답에는 `merged_at`이 들어가고, 단일 저장소 작업 상세 응답에는 두 스냅샷 SHA도 들어갑니다. 작업 행을 읽다가 NotFound가 아닌 오류가 나면 병합 기록을 저장하지 않아 기존 `repository_snapshots`를 병합 항목만 든 목록으로 덮어쓰지 않습니다.
- **되돌리기 규칙**: 병렬 수 1 작업은 예전처럼 프로젝트 폴더에서 되돌립니다. 병합된 worktree 작업은 프로젝트 폴더에서 기존 3-way `Transplant`로 되돌리며(다른 대화가 병합한 변경과 사용자의 미커밋 변경은 남고, 충돌이면 파일 목록을 돌려주고 아무것도 바꾸지 않음) 다음 작업 시작 때 `Sync`가 worktree를 맞춥니다. 아직 병합되지 않은 worktree 작업(대화 상태 `pending` 또는 `conflict`)은 그 대화의 worktree만 되돌리고 프로젝트 폴더는 건드리지 않으며, worktree가 이미 지워졌으면 명확한 오류를 돌려줍니다. 되돌리기 취소도 같은 대상을 따릅니다. 묶음은 같은 대상 규칙으로 프로젝트 폴더나 묶음 폴더를 고르고, 저장소를 이름순으로 모두 잠근 채 각 저장소의 패치를 만들어 `git apply --check`를 모두 통과한 뒤에만 적용하며, 충돌이 있으면 프로젝트 폴더 기준 경로 목록과 함께 아무 저장소도 바꾸지 않습니다. 적용 뒤에는 바뀐 저장소마다 되돌리기 전후 스냅숏을 `repository_snapshots`와 작업 ref에 저장하고, 적용 중 I/O 오류가 나면 적용된 저장소 이름을 알리며 그 기록을 남기고, 되돌리기 취소는 전부 아니면 전무로 되돌립니다. 묶음 되돌리기는 시작과 끝 tree가 같은 없어진 저장소는 건너뛰고(작업이 이미 있던 작업 트리 변경을 커밋만 해 HEAD만 달라도 건너뜀), 바꾼 저장소가 없어졌으면 그 이름을 알리며 어느 저장소도 바꾸지 않고 거부합니다. 되돌리기 취소는 되돌릴 변경이 있는 없어진 저장소를 같은 방식으로 거부합니다.
- **실행 중 검사**: 프로젝트 폴더를 바꾸는 되돌리기는 그 폴더에서 직접 실행 중인 작업(병렬 수 1)과 진행 중인 병합이 있으면 거부하지만, 다른 대화의 worktree에서 실행 중인 작업은 막지 않습니다. worktree를 바꾸는 되돌리기는 같은 대화에 실행 중인 작업이 있을 때만 거부합니다. 묶음 프로젝트 폴더는 같은 묶음 폴더에서 직접 실행 중이거나 저장소를 공유하는 실행 중 작업도 거부합니다.
- **프로세스 안전성**: `Take`와 `Transplant`는 공통 git 디렉터리(`CommonGitDir`) 기준으로 `internal/worktree`와 같은 프로세스 내 뮤텍스로 직렬화합니다. merge-tree 충돌 메시지를 파싱하므로 모든 git 호출에 `LC_ALL=C`를 사용합니다. 작성자와 커미터는 `shepherd <shepherd@localhost>`로 고정합니다.
- **보존 정책**: `task_checkpoint_retention_days`(기본값 30, `0`이면 비활성)에 따라 데몬 시작 직후 한 번, 그 뒤 매일 정리합니다. 병합 ref를 포함한 작업 ID별 ref를 모아 DB에 없는 작업과 기준 시각(`completed_at`, 되돌린 작업은 `reverted_at`)이 지난 작업의 ref를 지우고 `[checkpoint] pruned N refs in <dir>`를 로그로 남깁니다. worktree가 지워진 작업은 프로젝트 폴더를 통해 정리합니다. 묶음 작업의 저장소는 `repository_snapshots`와 체크포인트·프로젝트 폴더에서 모읍니다. 스냅샷 객체는 git 기본 gc(도달 불가 객체 2주 후 삭제)에 맡깁니다. 작업 삭제 시에는 행을 지우기 전에 ref를 지우고, 실패하면 로그만 남기고 다음 정리에서 다시 시도합니다.
- **알려진 한계**: 병렬 수 1 작업은 스냅샷이 프로젝트 작업 트리 전체이므로 작업 중 다른 프로세스가 만든 변경도 함께 포함됩니다. worktree 작업은 격리된 worktree를 찍으므로 다른 프로세스의 변경이 들어가지 않습니다. 데몬이 작업 중 비정상 종료하면 종료 스냅샷이 없고, 복구된 작업에는 조용한 부분 diff 대신 `checkpoint_error`가 기록됩니다. 내보내기·가져오기는 체크포인트 메타데이터만 옮기고 ref는 옮기지 않으므로 다른 곳에서 복원하면 diff 이력이 없습니다.
- **작업 삭제**: `queue.DeleteTask`가 행을 지우기 전에 병합 ref를 포함한 체크포인트 ref를 지우며, worktree가 지워졌으면 프로젝트 폴더에서 지웁니다. 묶음 작업은 `repository_snapshots`의 모든 저장소에서 지웁니다. 실패는 로그만 남기고 삭제를 막지 않습니다.

## 대화 (thread)

대화는 프로젝트의 대화 하나입니다(`ent/schema/thread.go`). 프로젝트 작업은 모두 대화 하나에 속하고, 목자 작업은 대화가 없습니다.

- **어느 대화인가**: `internal/queue/thread.go`가 작업을 만들 때 정하고, 모든 경로(API, MCP, CLI, 이슈, 스케줄, 재시도)가 같은 규칙을 씁니다. `thread_id`를 주면 그 대화에 들어가고, 닫힌 대화나 다른 프로젝트의 대화면 거부합니다. 이슈 작업은 이슈의 대화, 스케줄 작업은 스케줄의 대화, 그 밖의 작업은 프로젝트의 기본 대화에 들어가며, 각 대화는 처음 쓸 때 만듭니다. 재시도, 여기서부터 재시도, 핸드오프 후속 작업은 원 작업의 대화에 남습니다.
- **한 번에 하나**: 대화는 한 번에 작업 하나만 실행하고, 프로젝트는 최대 병렬 수만큼만 동시에 실행한다(기본 1). 충돌 중인 대화는 해결되기 전까지 디스패치되지 않는다. 처리기는 그 대화의 직전 작업을 실행한 양을 먼저 고른다.
- **세션**: 프로바이더 세션은 양이 아니라 대화에 있습니다. `session_reuse`가 켜져 있고, 새 세션 강제가 아니며, 같은 프로바이더가 같은 실행 폴더에서 만든 세션이면 이어 쓰고(`docs/parallel-worktrees.md` A), 아니면 새 세션으로 시작합니다. 실행이 끝나면 그 세션이 대화의 세션을 바꿉니다. 목자 지시는 프로젝트가 없는 `shepherd` 대화 하나에 세션을 두고, 검토와 순찰은 항상 새 세션입니다.
- **목록**: `GET /api/projects/:name/threads`는 세 모양으로 답합니다. 인자 없이 부르면 모든 대화를 돌려줍니다(CLI, worktree 정리, Task History 필터). `view=active&include=<ids>`는 프로젝트 화면이 여는 탭 줄 — 기본 대화, 대기·실행 중 작업이 있는 대화, `pending`·`conflict` 병합이 있는 대화, 그리고 include의 id — 을 돌려줍니다. `limit`/`page`/`q`는 마지막 활동이 늦은 순으로 모든 대화를 페이지 하나씩 돌려줍니다. 대화의 마지막 활동은 최신 작업의 `created_at`·`started_at`·`completed_at` 중 가장 늦은 값이고, 덮는 인덱스 `task_dashboard`에서 읽어 작업 출력을 건드리지 않습니다.
- **닫기**: chat과 schedule 대화는 대기·실행 중 작업이 없을 때 닫을 수 있고, default·issue·shepherd 대화는 닫지 않습니다. 스케줄의 다음 실행은 그 대화를 다시 엽니다.
- **병합 충돌**: 대화 worktree의 merge나 sync가 충돌하면 대화가 `merge_state=conflict`가 되고 충돌 파일이 `merge_detail`에 남으며 대기 작업은 실행되지 않습니다. 확인 필요 목록에 종류 `merge_conflict`(심각도 8, `ActionKind=resolve_merge_conflict`, Detail에 `thread_id`와 `conflict_files`)로 나오고, 지문은 대화의 updated_at을 쓰므로 같은 충돌 동안 유지되고 새 충돌이면 바뀝니다. 충돌 진입 순간 Discord와 웹 푸시로 한 번 알립니다. 해결 동작은 셋이며 대화에 실행 중인 작업이 있으면 모두 409입니다. `POST /api/threads/:id/resolve`(conflict에서만)는 `worktree.SyncWithMarkers`로 프로젝트 폴더 상태를 충돌 표시가 남는 모양으로 worktree에 합치고, 충돌 파일 목록과 빌드·시험 지시를 담은 우선순위 해결 작업을 그 worktree에 만든 뒤 대화를 `pending`으로 옮깁니다. 작업이 성공하면 평소 병합 경로가 `merged`로 만들고, 다시 충돌하면 자동 재시도 없이 `conflict`로 돌아갑니다. `POST /api/threads/:id/merge`(conflict 또는 pending)는 worktree 병합을 다시 시도해 `merged`, `none`, `conflict` 중 결과를 기록합니다. `POST /api/threads/:id/discard`(conflict에서만, 본문 `{"confirm": true}`)는 프로젝트 폴더를 건드리지 않고 대화 worktree와 브랜치만 지운 뒤 `none`으로 만들며, 대기 작업은 남아 있다가 다음 작업부터 새 worktree에서 시작합니다.
- **업그레이드**: 기동 때 `db.MigrateThreads`가 프로젝트마다 기본 대화를, 작업이 있는 이슈마다 이슈 대화를 만들고 기존 작업을 연결합니다. 프로젝트의 마지막 작업을 실행한 양이 그 뒤 다른 프로젝트 작업을 하지 않았으면 기본 대화가 그 양의 세션을 물려받아 업그레이드 뒤에도 대화가 이어집니다. 한 트랜잭션으로 실행하고, 다시 실행해도 바뀌는 것이 없습니다.

## 실시간 이벤트 (SSE)

`GET /api/events`는 데몬의 모든 이벤트를 모든 구독자에게 보냅니다(`internal/server/sse.go`; 구독자별 걸러 보내기는 없습니다). 큐 처리기는 작은 이벤트 구조체로 작업 이벤트를 보고(`internal/queue/processor.go`), 서버가 페이로드로 바꾸고(`internal/server/server.go`의 `WireProcessorCallbacks`), 대화 만들기와 변경은 큐의 대화 훅으로 구독자에게 도달합니다(`WireThreadEventCallbacks`).

모든 페이로드는 옛 필드(`sheep_name`, `project_name`)를 이름과 뜻 그대로 유지하고, 작업과 그 대화의 신원을 더합니다:

| 이벤트 | 때 | 더하는 필드 |
|---|---|---|
| `output` | 실행 중 작업의 출력 한 줄 | `task_id`, `thread_id`, `text` |
| `task_start` | 작업이 실행 시작 | `task_id`, `thread_id`, `prompt` |
| `task_complete` | 작업 완료 | `task_id`, `thread_id`, `summary` |
| `task_fail` | 작업 실패(복구한 패닉 포함) | `task_id`, `thread_id`, `error` |
| `task_stop` | 작업 정지(사용자 정지, 질문) | `task_id`, `thread_id`, `reason` |
| `task_update` | 작업의 되돌리기 상태 변경 | `task_id`, `thread_id`, `reverted_at` |
| `status_change` | 양의 상태 변경 | `status`; 작업이 원인일 때 `task_id`, `thread_id` |
| `thread_created` | 대화 만들기(작업 결정, 대화 API, 첫 사용) | `thread_id`, `project_name`, `title`, `kind`, `status` |
| `thread_updated` | 대화의 제목이나 열림·닫힘 변경 | `thread_id`, `project_name`, `title`, `status` |

신원 규칙:

- `task_id`와 `thread_id`는 0이면 빼서 보냅니다: 대화가 없는 목자 작업은 `thread_id`를 빼고, 작업과 무관한 `status_change`(오류→idle 자동 복구)는 둘 다 뺍니다.
- `thread_updated`는 제목, 열림·닫힘, 병합 상태 변경에서 발생한다. 페이로드는 `thread_id`, `project_name`, `title`, `status`만 싣므로 클라이언트는 병합 상태는 대화 목록에서 새로 갱신한다.
- 프로젝트가 없는 `shepherd` 대화는 대화 이벤트를 내지 않습니다 — 안의 세션 저장소일 뿐입니다.
- 나머지 이벤트(`provider_change`, `sheep_renamed`, `schedule_*`, `skill_*`)는 그대로입니다.

## 워크트리

`internal/worktree`는 대화(스레드)마다 호출자가 정한 `Manager.Root` 아래 git worktree 하나를 관리합니다. `internal/checkpoint`와 표준 라이브러리만 import하고 `ent`, `queue`, `server`는 import하지 않습니다.

- **지원 판정**: `Supported`는 프로젝트의 대화를 worktree에서 실행할 수 있는지 알려 줍니다. 프로젝트 폴더가 git 작업 트리 안에 있거나(`checkpoint.Probe`), 바로 안쪽의 모든 저장소가 `checkpoint.Probe`를 통과하고 각자 고유한 공통 git 디렉터리를 가지는 저장소 묶음이고, git이 2.40 이상이어야 합니다(`checkpoint.CheckGitVersion`). 이유는 저장소가 아닌 폴더, 확인에 실패한 묶음 저장소(그 저장소 이름 포함), 같은 저장소의 작업 트리인 자식 폴더 둘(두 폴더 이름 포함), git 실행 파일 없음, git이 30초 제한 안에 응답하지 않음, "dubious ownership" 같은 git의 거부, git 디렉터리나 bare 저장소 안의 폴더, 오래된 git을 구분합니다. `GET /api/projects/:name`은 이것을 `parallel_supported`와 `parallel_unsupported_reason`으로 돌려주고, 묶음의 정렬된 자식 저장소 이름 목록을 `repositories`로 더해 줍니다(단일 저장소나 저장소가 없는 폴더는 빈 목록). `PATCH`는 병렬 수 2 이상을 이 이유로 거부합니다. 프로젝트 설정 화면은 `repositories`를 읽어, 지원되는 묶음이면 병렬 수 구역에 안내를 보여 줍니다: 저장소 개수와 이름, 그리고 저장소 밖 파일은 대화 폴더에 들어오지 않고 병합되지도 않는다는 규칙입니다. 지원을 잃은 프로젝트의 실행은 프로젝트 폴더로 돌아가 이유를 남기고 병합하지 않으며, 지원되지 않는 폴더의 정리 경로는 worktree 단계를 건너뜁니다. 통과한 버전 확인은 프로세스가 사는 동안 기억하므로, 실패할 때만 `git --version`을 다시 실행합니다.
- **위치**: worktree는 `<Root>/<Project>/<Key>`에 있고 브랜치는 `shepherd/<Key>`입니다. `docs/parallel-worktrees.md`에 따라 호출자는 프로젝트 폴더 옆(`<parent>/<project>.worktrees`)을 `Root`로 두고, 아니면 설정 디렉터리 경로를 씁니다. 읽기와 정리 경로는 그 옆 폴더가 이미 있을 때만 쓰고 만들지 않으며, 없는 worktree를 만들 때 그 폴더를 만들어 보고 부모에 쓸 수 없으면 설정 디렉터리로 돌아갑니다. 프로젝트 작업 트리 안에는 두지 않습니다. worktree는 항상 저장소 전체이고, 프로젝트가 하위 폴더면 `WorkDir`는 worktree 최상위에 그 하위 폴더 prefix를 붙인 경로입니다.
- **시작점**: `Ensure`는 새 worktree를 `StartPoint` 스냅샷 커밋에서 만들고(미커밋 변경이 포함되고 커밋이 없는 저장소도 동작) 그 커밋을 기준점 ref `refs/shepherd/worktrees/<Key>/base`에 기록합니다. 같은 키의 worktree가 있으면 그대로 다시 쓰고 `StartPoint`는 무시합니다. 브랜치는 있는데 폴더가 지워졌으면 오래된 메타데이터를 prune하고, 기준점 ref가 있으면 브랜치를 그 기준점으로 옮긴 뒤 거기서 worktree를 다시 만들어 이미 프로젝트 폴더에 병합된 변경이 다음 `Merge`에서 되돌려지지 않게 합니다. 브랜치에 있던 병합되지 않은 커밋은 없어진 폴더의 변경과 함께 버려집니다. 기준점 ref가 없으면 예전처럼 브랜치에서 다시 만듭니다. 이렇게 다시 만든 경우 `Worktree.Recreated`가 참이고 작업 출력에 `🌳 worktree folder was missing; recreated from the last merged state` 줄이 남으며, `pending`이나 `conflict` 병합 상태였던 대화는 병합되지 않은 worktree 변경이 사라졌으므로 `none`으로 돌아갑니다.
- **저장소 묶음**: `Classify`가 프로젝트 폴더의 배치를 정하는 단일 출처입니다: `ProjectSingleRepository`, `ProjectRepositoryBundle`(바로 아래 폴더 중 `.git`이 폴더나 일반 파일인 git 작업 트리 최상위. 숨김 폴더, 심링크, `node_modules`, `<name>.worktrees`는 건너뛰고, 저장소 이름은 경로 조각과 git ref로 안전해야 하며 한글 이름과 안쪽 공백은 허용), 또는 한 줄 이유가 있는 `ProjectNotRepository`. 묶음의 worktree는 `<Root>/<Project>/<Key>/<repo>`에 있고 실행 폴더는 `<Root>/<Project>/<Key>`이며, 저장소마다 브랜치 `shepherd/<Key>`와 기준점 ref를 둡니다. `Ensure`는 저장소마다 현재 작업 상태(미커밋 변경 포함)를 직접 스냅숏하고(`StartPoint`는 단일 저장소에만 적용), 있는 worktree는 다시 쓰고, 나중에 생긴 저장소를 추가하며, 일부만 만들어진 묶음을 다음 호출에서 완성합니다. 프로젝트 폴더에서 없어진 저장소는 건드리지 않습니다. `Find`는 모든 저장소가 있어야 찾고, `List`는 묶음 하나를 항목 하나로 돌려주며, `Dirty`는 어느 저장소든 변경이 있으면 true, `Branches`는 이름순 합집합입니다. `Remove`는 모든 저장소의 worktree, 옵션에 따른 브랜치와 기준점, 묶음 폴더 자체를 지우고, 어느 저장소든 변경이 있거나 묶음 폴더에 관리 대상이 아닌 내용이 남아 있으면 `Force` 없이는 지우지 않고 `ErrDirtyWorktree`를 돌려줍니다. 저장소 잠금은 이름순으로 잡습니다. `Supported`는 git 버전이 충분하고 현재 모든 저장소가 `checkpoint.Probe`를 통과하며 같은 공통 git 디렉터리를 쓰는 자식 폴더가 둘 이상 없으면 묶음에 true를 돌려주며, 실패한 저장소 이름이나 공통 디렉터리를 공유하는 두 폴더 이름을 이유에 넣습니다.
- **묶음 디스패처 연동**: 병렬 수가 2 이상인 묶음 프로젝트는 작업마다 대화의 묶음 폴더(`SHEPHERD_WORKTREE`는 `<Root>/<Project>/<Key>`, `SHEPHERD_PROJECT_DIR`는 프로젝트 폴더)에서 실행합니다. 없는 묶음은 저장소마다 자기 스냅숏에서 만들고, 있는 묶음은 동기화하며, 동기화 충돌이면 실행하지 않고 대화를 `conflict`로 둡니다. 충돌 해결 작업은 `SyncWithMarkers`를 쓰고 프롬프트의 프로젝트 폴더 기준 경로(`web/f.txt`)는 묶음 실행 폴더와 맞습니다. `session_dir`는 묶음 폴더로 기록되어 같은 대화의 다음 작업이 같은 묶음과 세션을 이어 씁니다. 작업 체크포인트는 저장소마다 스냅숏을 찍습니다(작업 체크포인트 절 참고). 성공한 실행은 모든 저장소를 전부 아니면 전무로 병합하고 `🔀 merged N file(s) in M repositories into the project folder` (`in 1 repository` when M is 1)를 출력한 뒤 `OutsideChanges` 결과를 `🔀 N file(s) outside the repositories were not merged: …`로 알립니다(잘렸으면 `(scan truncated)`). 충돌이면 프로젝트 폴더의 어느 저장소도 바뀌지 않고 `merge_detail`에 `web/f.txt` 같은 프로젝트 폴더 기준 경로가 남습니다. 실패·중지된 묶음이 깨끗하지 않으면 작업의 종료 상태 기록 전에 대화를 `pending`으로 두고 복구도 같은 pending 경로를 쓰며, 해결/다시 병합/변경 버리기, 정리(대화·프로젝트 삭제, 정리기, worktree 목록, pending·conflict 대화가 있을 때 병렬 수 1 낮추기 거부), 지원 상실 시 폴백(프로젝트 폴더에서 실행, 이유 출력, 병합 없음)은 묶음을 아는 매니저 메서드를 씁니다. 다른 배치의 옛 worktree는 새 배치의 `List`에 나오지 않고 정리가 지우지 않으며, 묶음→단일 저장소 경로 충돌은 옛 묶음 폴더를 덮어쓰지 않고 `ErrPathOccupied`로 실패합니다. 단일 저장소→묶음 실행은 옛 단일 worktree 폴더 아래에 저장소 worktree를 만들어 그 폴더의 다른 파일들이 `OutsideChanges`에 나오고 병합되지 않은 파일로 보고됩니다. 묶음의 작업 변경 보기, diff, 패치, 되돌리기, 되돌리기 취소가 동작합니다(작업 체크포인트 절 참고). 저장소는 하나씩 차례로 처리하므로, 묶음이 실행 전(만들기 또는 동기화, 시작 스냅숏)과 실행 뒤(끝 스냅숏, 병합)에 더하는 시간은 저장소 수에 따라 늘어납니다. 데몬을 거쳐 작은 저장소로 잰 값은 3개일 때 실행 전 0.28–0.42초와 실행 뒤 0.31–0.40초, 10개일 때 0.81–1.28초와 0.93–1.27초입니다(표는 `docs/parallel-worktrees.md`).
- **제거**: `Remove`는 깨끗하지 않거나 추적되지 않은 파일이 있는 worktree를 `Force` 없이 지우면 `ErrDirtyWorktree`를 돌려줍니다. 이미 없는 worktree를 지우는 호출은 성공입니다. `DeleteBranch`는 어느 worktree도 checkout하지 않은 `shepherd/<Key>` 브랜치와 기준점 ref를 지웁니다. git이 지우지 못한 파일이 있다고 답하면(Git for Windows와 `nul` 파일) git은 이미 worktree 등록을 지운 상태이므로, `Remove`가 남은 폴더를 직접 지웁니다.
- **병합과 동기화**: `Merge`는 `docs/parallel-worktrees.md`의 방법 A를 따릅니다. 프로젝트 폴더와 worktree를 스냅샷하고(`Pre`/`Post`는 프로젝트 폴더 스냅샷), 기록된 기준점을 merge base로 `git merge-tree --write-tree`를 실행한 뒤 결과를 `git apply`(`--index` 없이)로 적용합니다. 프로젝트 HEAD, 브랜치, 사용자의 인덱스는 건드리지 않고, 미커밋·스테이징된 사용자 변경은 남으며, 에이전트 커밋은 작업 트리 변경으로 펼쳐집니다. 성공하면 기준점을 worktree 스냅샷으로 옮겨 다음 `Merge`가 `UpToDate`가 되게 합니다. `Sync`는 반대 방향으로 같은 방식으로(프로젝트 스냅샷을 theirs로, 병합되지 않은 worktree 변경은 유지) 동작하고 기준점을 프로젝트 스냅샷으로 옮깁니다. 충돌이면 파일 목록과 함께 `State Conflict`를 돌려주고 양쪽 폴더를 바꾸지 않으며 기준점도 옮기지 않습니다. `SyncWithMarkers`는 같은 sync 병합을 하되 충돌 결과도 git 충돌 표시가 들어간 파일로 worktree에 적용하고(프로젝트 폴더는 바꾸지 않음) 기준점을 프로젝트 스냅샷으로 옮기므로, 에이전트가 그 자리에서 표시를 풀면 다음 `Merge`는 해결분만 반영합니다. `DryRun`은 폴더와 ref를 바꾸지 않고 `Merged`, `UpToDate`, `Conflict`만 보고합니다.
- **묶음 병합과 동기화**: 저장소 묶음에서도 `Merge`, `Sync`, `SyncWithMarkers`는 단일 저장소와 같은 API와 상태를 유지합니다. `Merge`는 모든 프로젝트 저장소와 묶음 worktree 저장소를 스냅숏하고 저장소마다 기준점 ref를 읽어, 바뀐 저장소마다 `merge-tree`와 `git apply --check`를 먼저 끝낸 뒤에만 적용합니다. worktree 트리가 기준점 트리와 같은 저장소는 건너뜁니다. 어느 저장소든 충돌하면 프로젝트 폴더 기준 경로(`web/f.txt`)와 함께 `State Conflict`를 돌려주고 아무것도 적용하지 않으며 기준점도 옮기지 않습니다. 전부 깨끗하면 바뀐 저장소에만 적용하고 그 저장소들의 기준점을 worktree 스냅숏으로 옮깁니다. `Result.Repositories`는 저장소 이름순으로 저장소별 `Pre`/`Post` 스냅숏을 담고, 묶음에서는 최상위 `Result.Pre`/`Result.Post`가 비며 단일 저장소 결과는 그대로입니다. `Sync`는 반대 방향으로 같은 전부 아니면 전무 확인을 하고, 프로젝트 폴더에 새로 생긴 저장소를 프로젝트 스냅숏에서 묶음에 추가합니다(`Conflict`나 `DryRun`에서는 추가하지 않음). 저장소의 묶음 worktree 폴더가 없는데 브랜치가 남아 있으면 `Sync`와 `SyncWithMarkers`는 다시 만들지 않고 `ErrWorktreeNotFound`를 돌려줍니다(호출자가 `Ensure`를 부릅니다). `SyncWithMarkers`는 충돌한 저장소에 git 충돌 표시를, 나머지 저장소에 깨끗한 프로젝트 변경을 가져오고, 기준점을 옮기기 전에 모든 저장소의 패치를 먼저 적용하므로(적용이 실패하면 기준점이 하나도 옮겨지지 않고 다시 부르면 충돌이 그대로 보고됩니다) 표시를 푼 뒤 `Merge`가 깨끗하게 끝나게 합니다. `DryRun`은 폴더와 ref를 바꾸지 않습니다. 저장소 잠금은 이름순으로 잡습니다. 일부 저장소를 적용한 뒤 적용이 실패하면 오류에 적용된 저장소와 적용되지 않은 저장소가 들어가고(`applied: api; not applied: docs, web`) 적용된 저장소의 기준점만 옮겨져 있으며, 실패한 호출도 지금까지 모은 스냅숏을 `Result.Repositories`로 돌려주므로, 다시 `Merge`하면 남은 저장소만 적용되고 같은 변경이 두 번 적용되지 않습니다. 알려진 한계: 실패한 저장소의 일부 작업 트리 변경은 되돌리지 않으며, 프로젝트 폴더에서 없어진 저장소는 `Merge`와 `HasUnmergedChanges`가 무시하고, 적용 뒤 스냅숏 자체가 실패하면 그 저장소의 `Post`는 비어 있으며, `Merge`는 현재 모든 저장소의 worktree가 이미 있어야 하고(새 저장소는 `Ensure`나 `Sync`가 추가), 저장소 밖 파일은 병합하지 않습니다.
- **안전**: 경로 구분자, `..`, 공백, git ref에 쓸 수 없는 글자가 들어간 키는 거부하고 프로젝트 이름은 경로 조각 하나여야 합니다. `Root` 아래 경로, `shepherd/` 아래 브랜치, `refs/shepherd/` 아래 ref만 만들고 옮기고 조회하고 지우므로, 사용자가 만든 worktree·브랜치·ref는 `List`에 나오지 않고 지워지지 않습니다. `List`는 관리 중인 worktree만 돌려줍니다. git 탭의 커밋 그래프와 브랜치 목록은 `refs/shepherd/*`, `shepherd/` 브랜치, 연결된 worktree의 HEAD를 빼므로(`git log --single-worktree --all`) 대화 worktree가 사용자 기록처럼 보이지 않습니다.
- **정리와 보존**: `internal/queue/worktree_prune.go`에 정리 규칙 표가 있고, 체크포인트 정리기와 같은 주기(기동 뒤 한 번, 그 뒤 하루에 한 번)로 돕니다. 닫힌 대화이면서 `merge_state`가 `none`이나 `merged`인 경우, 그리고 이슈가 `done`이고 `merge_state`가 `merged`인 이슈 대화는 worktree와 `shepherd/` 브랜치를 바로 지웁니다. 열린 대화이면서 `merged`인 대화는 마지막 활동 뒤 `worktree_retention_days`(기본 7일, 0이면 이 기간 규칙만 끔)가 지나면 worktree만 지웁니다. 이때 브랜치를 기준점으로 옮기고 기준점 ref는 남겨 두므로, 다음 작업의 `Ensure`가 병합된 상태에서 worktree를 다시 만듭니다. 실행 중이거나 대기 작업이 있는 대화, `pending`이나 `conflict` 상태의 대화는 자동으로 지우지 않습니다. `Root` 아래에 있지만 대화가 없는 고아 worktree와 대화가 없는 `shepherd/` 브랜치는 기준점 대비 변경이 없을 때만 지우고, 변경이 있으면 경로를 로그에 남기고 둡니다. 프로젝트마다 `[worktree] removed N worktrees in <project>`를 남깁니다. 지우기 실패(예: Windows에서 열린 파일 때문에 폴더 삭제 실패)는 로그로 남기고 나머지 정리를 계속하므로 다음 주기에 다시 시도합니다. `Root` 밖의 사용자 worktree와 `shepherd/` 밖의 브랜치는 건드리지 않습니다. 같은 경로에 다시 만든 worktree의 세션 이어 쓰기는 프로바이더가 지원하면 이어 쓰고(`docs/parallel-worktrees.md` A), 아니면 실행기가 새 세션으로 시작합니다.
- **대화·프로젝트 삭제**: `DELETE /api/threads/:id`는 닫힌 기본 대화가 아닌 대화만 지우며 worktree와 `shepherd/` 브랜치를 함께 지웁니다. 병합되지 않은 변경(pending/conflict 또는 기준점 대비 변경)이 있으면 `force=true`가 필요하고 없으면 409입니다. 작업 기록은 같은 트랜잭션에서 작업의 대화 연결만 끊어 남깁니다. `DELETE /api/projects/:name`도 프로젝트의 worktree와 `shepherd/` 브랜치를 지우고, 병합되지 않은 변경이 있는 대화가 있으면 `force=true`(`shepherd project remove --force`)가 필요하며 작업 기록의 대화 연결도 끊습니다. `GET /api/projects/:name/worktrees`는 남아 있는 대화 worktree의 경로·크기·마지막 활동·병합 상태를 돌려주고, `POST /api/projects/:name/worktrees/prune`은 같은 규칙으로 그 프로젝트만 정리합니다(프로젝트 설정 화면의 목록과 "지금 정리" 버튼).
- **동시성**: `Ensure`, `List`, `Remove`, `Merge`, `Sync`는 저장소 공통 git 디렉터리(`git rev-parse --git-common-dir`) 기준으로 프로세스 안에서 직렬화하며, `checkpoint.Take`·`checkpoint.Transplant`와 같은 잠금을 공유합니다. git 호출은 체크포인트와 같은 `LC_ALL=C` 환경에서 실행합니다.
- **알려진 한계**: 적용 전에 `git apply --check`를 실행하므로 충돌이나 패치 검사 실패는 양쪽 폴더를 바꾸지 않습니다. `git apply` 중 I/O 실패나 적용 후 스냅샷·기준점 ref 갱신 실패는 되돌리지 않으므로 대상 폴더가 일부만 적용되거나 기준점이 낡은 채 남을 수 있습니다. 묶음에서는 적용된 저장소의 기준점이 옮겨진 채 남고 실패한 저장소의 작업 트리를 살펴봐야 할 수 있으며, 다시 `Merge`하면 남은 저장소만 적용합니다. 잠금은 프로세스 안에서만 유효하므로 외부 프로세스가 같은 작업 트리를 동시에 고치는 것은 막지 못합니다. 서브모듈, 심볼릭 링크, 바이너리 파일, 큰 트리, 커밋 없는 저장소 병합은 측정하지 않았습니다(`docs/parallel-worktrees.md` 참고).

## 작업 환경 변수

실행은 자식이 띄우는 프로세스에 자기 신원을 넘긴다(#25). `envutil.ShepherdTaskEnv`가 변수 목록의 단일 출처이고, 프로바이더 자식 프로세스(`worker.applyTaskEnv`), `shepherd mcp` stdio 자식 설정(`GetMCPConfigJSON`, `codexArgs`), embedded 셸 도구(`ExecuteOptions.TaskEnv`), worktree 준비 run 단계(`worktree.SetupOptions`)가 같은 세트를 나른다:

| 변수 | 값 | 생략되는 경우 |
|---|---|---|
| `SHEPHERD_SLOT` | 작업의 프로젝트 슬롯 번호 | 항상 존재 — 한 번에 하나만 실행하는 프로젝트는 `0` |
| `SHEPHERD_TASK_ID` | 큐 작업 번호 | 실행이 큐 작업에 속하지 않을 때 |
| `SHEPHERD_THREAD_ID` | 대화(thread) 번호 | 작업에 스레드가 없을 때 |
| `SHEPHERD_PROJECT_DIR` | 원래 프로젝트 폴더 | 실행에 프로젝트가 없을 때 |
| `SHEPHERD_WORKTREE` | 실행의 worktree 폴더 | worktree에서 실행 중이 아닐 때 |

슬롯은 디스패처의 `slotAllocator`(`internal/queue`)가 준다: `executeTask`가 프로젝트에서 실행 중인 다른 작업이 쓰지 않는 가장 작은 번호를 잡오고, 실행이 끝나면 놓는다. 같은 tick에 디스패치되는 두 작업은 서로 다른 번호를 받고, 끝난 번호는 다음 작업에 재사용된다. 맵은 메모리 전용이다 — 데몬 재시작 때 `RecoverStuckTasks`가 실행 중이던 작업을 모두 실패 처리하므로, 새로 비어 있는 맵이 빈 실행 집합과 맞는다. 병렬 수 2 이상인 프로젝트의 작업에는 시스템 프롬프트에 포트·DB 이름에 `SHEPHERD_SLOT`을 더하라는 짧은 안내(`parallelRunSection`)가 들어가고, 병렬 수 1인 프로젝트의 프롬프트는 변경 전과 같다.

## 엔티티 관계

```
Sheep pool               # 양은 프로젝트에 묶이지 않고, 작업이 쉬는 양을 고름
Project 1:N Task         # 프로젝트는 여러 작업을 가짐
Sheep 1:N Task           # 양은 여러 작업을 실행 (한 번에 하나)
Project 1:N Schedule     # 프로젝트는 여러 스케줄을 가짐
Project 1:N Thread       # 프로젝트는 여러 대화(thread)를 가짐
Thread 1:N Task          # 프로젝트 작업은 모두 대화 하나에 속함
Issue 0:1 Thread         # 이슈의 작업은 대화 하나를 함께 씀
Schedule 0:1 Thread      # 스케줄의 작업은 대화 하나를 함께 씀
Project 0:N Skill        # 프로젝트는 프로젝트 범위 스킬을 가질 수 있음
(global) 0:N Skill       # project_id가 없는 스킬은 글로벌
```

## 주요 기술적 결정

| 결정 | 이유 |
|------|------|
| AI에 CLI 서브프로세스 사용 | API 키 관리 불필요; Claude Code가 인증 처리 |
| SQLite + Ent ORM | 타입 안전, 코드 자동 생성, 외부 DB 의존성 없음 |
| Fiber HTTP 프레임워크 | 빠르고 Express 스타일 API, 내장 미들웨어 |
| WebSocket 대신 SSE | 더 단순, HTTP 네이티브, 단방향 스트리밍에 충분 |
| Svelte (JS만 사용) | 경량, TypeScript 복잡성 없음 |
| go:embed로 WebUI 내장 | 단일 바이너리 배포, 별도 정적 서버 불필요 |
| 임베디드 직접 실행 엔드포인트 | CLI `shepherd "..."`가 `/api/embedded/run`으로 cwd에서 에이전트를 실행해 매니저·양·큐를 우회 |
| Rod로 브라우저 자동화 | Chromium DevTools Protocol, 외부 브라우저 드라이버 불필요 |
| 설정 기반 인증 | 단일 사용자 도구; DB에 사용자 테이블 불필요 |
| 양 풀, 작업 기준 배정 | 프로바이더·모델은 작업마다 결정(작업 → 이슈 → 프로젝트 → 전역). 양은 프로젝트 사이에서 재사용됨 |
| 세션은 대화에 | 다음 작업을 어느 양이 실행해도 대화가 이어짐. 브라우저 세션과 양의 기억은 양 단위로 둠: 양 하나는 한 번에 작업 하나만 하므로 동시에 나눠 쓰는 일이 없음 |
| 성공하면 자동 병합, 충돌에서만 확인 요청 | 병렬 대화는 수작업 없이 한 폴더로 모여야 하고, 틀린 추측이 손해를 보는 유일한 경우가 충돌이므로 여기서 멈추고 묻는다(해결/병합/버리기) |
| 양 하나는 작업 하나 | 양 상태, 서킷 브레이커, 실시간 출력, 브라우저 프로필이 모두 "양 하나 = 실행 하나"를 전제로 한다. 병렬을 늘리려면 양을 더 만든다 |
| git이 아닌 프로젝트는 직렬 | worktree에는 git 저장소와 git 2.40 이상이 필요하다. 병렬 수를 1로 고정하고 설정 화면이 이유를 보여 준다 |
| 대화 단위로 일 | 이슈가 곧 대화(재시도·검토 회차가 같은 worktree와 브랜치를 재사용)이고, 그 옆에 자유롭게 "새 대화"를 연다. 세션은 양이 아니라 대화에 산다 |

검토하고 버린 방식:

- **같은 폴더에서 여러 양을 동시에 실행**: 파일, 빌드 산출물, 체크포인트가 섞이고, 체크포인트가 폴더 전체를 스냅숏하므로 되돌리기가 정확하지 않게 된다.
- **작업마다 폴더 전체 복사**: git이 아니어도 되지만 무겁고, 결과를 되돌려 합칠 방법이 없다.
- **양 하나에 실행 슬롯 여러 개**: 양 상태, 서킷 브레이커, 스트리밍 출력, 브라우저 프로필이 "양 하나, 실행 하나"를 전제로 만든다.

## 멀티 프로바이더 아키텍처

```
AgentProvider (인터페이스)
├── ClaudeProvider    # claude --print --output-format json
├── OpenCodeProvider  # opencode -p <prompt> --resume <session>
└── AutoRouter        # 프롬프트 분석 → 최적 프로바이더 선택
                      # Rate limit 시 자동 폴백
```

양마다 프로바이더와 선택적 모델 하나를 가집니다. 작업의 프로바이더·모델을
어떻게 정하는지는 위 배정 규칙(`internal/assign`) 절을 참고하십시오.

## 보안 모델

- **인증**: JWT + bcrypt, 설정 기반 단일 사용자
- **JWT 자동 생성**: 첫 시작 시 32바이트 랜덤 시크릿
- **빈 JWT 거부**: 401 반환 (익명 접근 차단)
- **CORS**: `SHEPHERD_CORS_ORIGIN` 환경변수로 설정 가능
- **Git 입력 검증**: 브랜치명, 커밋 해시, 파일 경로 검증
- **경로 순회 보호**: Docs 엔드포인트는 프로젝트 내 `.md` 파일만 제공
- **레포에 시크릿 없음**: 설정 파일은 `~/.shepherd/`에 위치, 프로젝트 디렉토리 아님
- **Worktree 준비 명령**: 프로젝트 `worktree_setup`의 `run` 단계는 대화 worktree에서 데몬 사용자 권한으로 셸 명령을 실행합니다. 인증된 `PATCH /api/projects/:name` 설정 API로만 바꿀 수 있고, 에이전트가 쓰는 MCP 도구 중 프로젝트 설정을 바꿀 수 있는 도구는 없으므로 에이전트가 준비 명령을 추가하거나 바꿀 수 없습니다. `copy`/`link` 경로는 프로젝트 폴더 안의 상대 경로만 허용합니다(`..`, 절대 경로, `.git`, 심볼릭 링크 탈출 거부)
