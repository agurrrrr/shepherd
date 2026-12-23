# Shepherd

AI 코딩 에이전트 무리를 내 서버에서 관리하는 관제실입니다. 양은 공유 풀로, 양마다 프로바이더와 모델이 있고, 관리자 에이전트("목자")가 일을 나눠 주고 진행을 지켜보며 결과를 검토합니다. 이 모든 일을 하나의 Web UI에서 다룹니다.

> For the English version, see [README.md](README.md).

![Shepherd 대시보드](assets/webui-dashboard.png)

## 주요 특징

- **공유 양 풀.** 양을 직접 만들고 프로바이더와 모델을 정합니다. 모든 작업은 조건에 맞는 쉬는 양이 실행하고, 양들은 병렬로 일하며 출력은 실시간으로 스트리밍됩니다.
- **프로젝트별 병렬 작업.** 병렬 수를 2 이상으로 정하면 대화가 동시에 실행되고, 각 대화는 자기 git worktree에서 일합니다. 성공한 실행은 프로젝트 폴더로 자동 병합하고, 충돌이 나면 사용자의 결정을 기다립니다.
- **양 떼를 관리하는 목자.** 원하는 일을 목자에게 말하면, 목자가 이슈를 쓰고 알맞은 프로젝트의 작업으로 실행합니다. 작업이 끝나면 목자가 깨어나서 결과를 검토합니다.
- **모든 변경은 되돌릴 수 있습니다.** 작업이 시작하기 전과 끝난 뒤의 작업 트리를 스냅숏으로 남기므로, 작업이 정확히 무엇을 바꿨는지 보고 되돌릴 수 있습니다.
- **다양한 AI 백엔드.** Claude Code, OpenCode, Pi, Grok, Codex, Antigravity CLI를 지원하고, 내장 에이전트로 로컬 모델이나 호스팅 모델을 쓸 수 있으며, 세 모델이 합의하는 MAGI 엔진도 있습니다.
- **프로젝트 기억.** 프로젝트마다 이슈 트래커와 위키가 있고, 에이전트가 이를 읽고 갱신합니다.
- **내 컴퓨터에서 실행.** Web UI가 내장된 Go 바이너리 하나로 동작합니다. PWA로 설치하면 푸시 알림도 받을 수 있습니다.

## Web UI

### 대시보드

대시보드에서 양 떼 전체를 한눈에 봅니다. 어떤 양이 일하고 어떤 양이 쉬는지, 실행 중인 모든 작업의 실시간 출력, 프로젝트별·모델별 토큰 사용량(5시간부터 1년까지), 최근 작업이 한 화면에 나옵니다. 실행 중인 양의 카드에서 추가 지시를 보낼 수 있습니다. 모니터링 화면은 실행 중인 작업을 모두 나란히 보여 줍니다.

### 목자

목자는 자기 프로젝트가 없는 관리자 에이전트입니다. 목자는 코드를 직접 고치지 않고, 이슈를 통해 일을 위임합니다.

1. 콘솔에서 목자에게 지시합니다.
2. 목자가 이슈를 만들거나 고른 뒤, 알맞은 프로젝트의 작업으로 **감시**를 켠 상태로 실행합니다.
3. 감시 중인 작업이 끝나면 목자가 깨어나서 결과를 검토합니다. 그리고 이슈를 닫거나, 지침을 더해서 다시 실행하거나, 후속 이슈를 엽니다.
4. 주기적인 **순찰**이 LLM 없이 코드만으로 모든 프로젝트를 점검합니다. 실패하거나 멈춘 작업처럼 새로 생긴 문제가 있을 때에만 목자를 깨웁니다.

![목자 콘솔](assets/webui-shepherd-console.png)

목자 화면에는 목자 작업 기록, 순찰 기록, **전 프로젝트 이슈 보드**, 그리고 사용자의 결정이 필요한 항목을 모은 **확인 필요** 목록도 있습니다. 권한 단계(보고만, 계획, 실행, 전권)와 하루 깨우기 횟수, 동시 위임 수, 비용 상한으로 목자의 행동 범위를 제한합니다. 이 설정은 모두 **Settings → 목자**에서 합니다.

![전 프로젝트 이슈 보드](assets/webui-issue-board.png)

![확인 필요](assets/webui-shepherd-attention.png)

### 프로젝트 작업 공간

프로젝트마다 **Live Output**, **Task History**, **Files**, **Git**, **Schedules**, **Skills**, **Issues**, **Wiki**, **Settings** 탭이 있는 작업 공간이 있습니다. Live Output는 기본 대화와 작업이 실행 중이거나 대기 중인 대화, 사용자의 결정을 기다리는 병합이 있는 대화의 탭으로 열립니다. 탭마다 출력·입력창·중지 버튼·실행 중인 양·병합 상태 배지가 있고, 이름을 바꾸거나 닫거나 다시 열 수 있습니다. 나머지 대화는 페이지 단위로 불러오는 검색 가능한 대화 목록에 있으며, 목록에서 고르거나 `?thread=<id>` 링크로 들어오거나 **새 대화**를 만들면 탭으로 열립니다. 모든 작업은 정확히 한 대화에 속합니다. 이슈 작업은 이슈의 대화에서(이슈가 곧 대화 하나), 스케줄 작업은 스케줄의 대화에서 실행되고, 그 외 작업은 프로젝트의 기본 대화로 갑니다. Live Output에서 작업을 보내고, 실행 중인 작업에 지시를 추가하거나 작업을 중단합니다. 화면 위쪽에서 프로젝트의 기본 프로바이더와 모델을 정할 수 있고("전역 기본값 따르기" 선택지 포함), 현재 작업의 실행 중인 양과 상태가 표시됩니다. 작업에 고정된 양은 없고, 조건에 맞는 쉬는 양이 실행합니다.

![프로젝트 Live Output](assets/webui-project-output.png)

- **Files**: 프로젝트 파일을 둘러보고 내려받습니다.
- **Git**: 커밋 그래프, 브랜치, diff를 봅니다. 브라우저에서 stage, commit, 가져오기(fetch), 풀(pull), push를 할 수 있습니다. 가져오기는 작업 트리를 건드리지 않고 ahead/behind 숫자를 원격에서 갱신하고, 풀은 현재 브랜치를 upstream에서 갱신합니다. 로컬과 원격이 갈라지면 rebase 또는 merge를 고르고, 충돌이 나면 pull 전 상태로 되돌린 뒤 충돌 파일 목록을 보여 줍니다. 같은 저장소에서 작업이 실행 중이면 풀은 거부됩니다. 프로젝트 폴더가 저장소가 아닌 일반 폴더이고 안에 git 저장소가 여러 개 있으면 탭이 저장소 목록을 보여 주고, 고른 저장소를 기준으로 그래프·브랜치·변경이 동작합니다. 폴더 자체가 저장소인 경우는 이전과 같습니다.
- **Issues**: 설계, 기능, 버그 유형의 작은 이슈 트래커입니다. **실행**을 누르면 이슈가 대기열의 작업이 되고, 작업과 이슈의 연결이 유지됩니다.
- **Schedules**: cron이나 일정 간격으로 작업을 자동으로 만듭니다.
- **Settings**: 병렬 수, worktree 준비 단계, worktree 목록과 **지금 정리**, 양이 쓸 MCP 서버 같은 프로젝트별 옵션을 정합니다.

### 병렬 작업

프로젝트는 기본값으로 한 번에 한 작업만 실행합니다. 프로젝트 **Settings** 탭의 병렬 수(최대 8)를 2 이상으로 정하거나 `PATCH /api/projects/:name`(`{"parallelism": 2}`)로 정하면 대화가 동시에 실행됩니다:

![프로젝트 설정](assets/webui-project-settings.png)

- 각 대화는 프로젝트 폴더 옆의 자기 git worktree(`<부모 폴더>/<프로젝트>.worktrees/...`, `shepherd/` 브랜치)에서 일합니다. 새 worktree는 프로젝트 폴더의 현재 상태 스냅숏(미커밋 변경 포함)에서 시작하고, 실행 전에 폴더와 동기화됩니다.
- 성공한 실행은 변경을 프로젝트 폴더로 자동 병합하고 대화는 **병합됨**이 됩니다. 사용자의 HEAD, 브랜치, index는 건드리지 않으며 폴더의 미커밋 변경은 병합 뒤에도 남습니다.
- 병합 충돌이 나면 프로젝트 폴더는 그대로 두고 대화는 충돌 파일과 함께 **충돌**이 됩니다. **확인 필요** 목록에 뜨며, 병합 상태 카드에서 **양에게 해결 맡기기**, (폴더를 직접 고친 뒤) **지금 병합**, **변경 버리기** 중 하나를 고릅니다. 충돌이 해결되기 전까지 이 대화의 새 작업은 실행되지 않습니다.
- 실패하거나 중지된 작업은 병합되지 않습니다: 변경이 worktree에 남은 동안 대화는 **병합 대기** 상태가 되고, 지금 병합 또는 변경 버리기로 정리합니다.

![병합 충돌 카드](assets/webui-merge-conflict-card.png)

실제로 동시에 도는 수는 프로젝트 병렬 수, 조건에 맞는 쉬는 양의 수, 전역 `max_concurrent_tasks`, 프로바이더별 `concurrency_limits` 중 가장 작은 값입니다.

알아 둘 점:

- **병렬 작업에는 git 2.40 이상과 저장소 배치가 필요합니다.** 병렬 수 2 이상은 데몬의 `PATH`에 있는 `git`이 2.40 이상이고 프로젝트 폴더가 git 저장소 안에 있거나, git 저장소를 바로 안에 둔 일반 폴더(저장소 묶음)일 때 허용됩니다. 묶음에서는 모든 자식 저장소가 git 확인을 통과해야 하고 각자 고유한 공통 git 디렉터리를 가져야 하며, 아니면 프로젝트는 직렬로 남고 이유에 그 저장소 이름이, 같은 저장소의 작업 트리인 자식 폴더 둘이면(예: `app`과 연결된 `app-hotfix` worktree) 두 폴더 이름이 들어갑니다. `.git` 폴더가 빈 자식 폴더도 저장소로 세어지고 `not inside a git working tree`로 그 확인에 실패합니다. `GET /api/projects/:name`은 묶음의 바로 안쪽 저장소 이름 목록을 `repositories`로(단일 저장소나 저장소가 없는 폴더는 빈 목록), 지원 여부를 `parallel_supported`로 돌려주며 지원하지 않으면 `parallel_unsupported_reason`을 줍니다. `PATCH /api/projects/:name`은 병렬 수 2 이상을 그 이유로 거부합니다. 그 밖의 이유는 어느 배치도 아닌 폴더, git을 찾지 못함, git이 제한 시간 안에 응답하지 않음, git이 폴더를 거부함(예: "dubious ownership"), git이 너무 오래됨입니다. 이미 병렬 수가 2 이상인 프로젝트가 지원을 잃으면(묶음 저장소가 모두 없어지거나 git이 저장소 하나를 거부하면) 작업은 프로젝트 폴더에서 실행되고 출력에 이유를 남기며 병합하지 않습니다.
- **저장소 묶음 프로젝트**는 대화마다 프로젝트 폴더 옆의 묶음 폴더(`<부모 폴더>/<프로젝트>.worktrees/<프로젝트>/thread-<id>/`)에서 실행합니다. 저장소마다 프로젝트 폴더와 같은 상대 경로에 worktree가 있어 `web`에서 `../api`를 읽으면 같은 대화의 `api`를 읽습니다. 성공한 실행은 모든 저장소를 전부 아니면 전무로 병합합니다. 어느 저장소든 충돌하면 프로젝트 폴더의 어느 저장소도 바뀌지 않고 대화는 `web/f.txt` 같은 프로젝트 폴더 기준 경로와 함께 **충돌**이 됩니다. 저장소 밖 파일(`.env`, `docker-compose.yml` 등)은 자동으로 들어오지 않고 병합되지 않습니다. 준비 단계로 넣으십시오. 대화가 그 파일을 만들거나 고치면 병합 줄 다음에 작업 출력에 목록이 나옵니다. 작업 변경 보기, 파일별 diff, 패치, 되돌리기, 되돌리기 취소는 저장소마다 동작하며 `web/f.txt` 같은 프로젝트 폴더 기준 경로로 합쳐집니다. 되돌리기는 모든 저장소를 먼저 확인하고 충돌이 있으면 어느 저장소도 바꾸지 않습니다. **Settings** 탭의 병렬 수 구역은 묶인 저장소 이름과 저장소 밖 파일 규칙을 보여 줍니다. 묶음의 작업은 실행 전(worktree 만들기 또는 동기화)과 실행 뒤(병합)에 저장소마다 시간을 씁니다. Linux, git 2.47에서 잰 값은 작은 저장소 3개일 때 앞뒤 각각 0.3–0.4초, 10개일 때 0.8–1.3초이고, 저장소마다 파일이 2,000개 있으면 0.7–1.0초와 2.2–3.3초입니다(표는 [docs/parallel-worktrees.md](docs/parallel-worktrees.md)). Windows에서는 재지 않았습니다.
- **추적되지 않는 파일은 worktree에 없습니다**(`.env`, `node_modules`, 빌드 캐시). 프로젝트별 준비 단계(**Settings** 탭의 Worktree 준비, 또는 `PATCH /api/projects/:name`의 `worktree_setup`)로 채웁니다: `copy`(파일·폴더 복사), `link`(심링크), `run`(worktree 실행 폴더에서 셸 명령). 단계는 새 worktree의 첫 작업 전에 순서대로 실행되고, 그 산출물은 프로젝트 폴더로 병합되지 않습니다.
- **한 대화의 변경은 병합 전까지 다른 대화에서 보이지 않습니다.** 탭의 병합 배지가 상태를 보여 줍니다.
- **worktree는 자동으로 정리됩니다.** 닫힌 대화와 끝난 이슈 대화는 worktree와 브랜치를 잃고, 열린 병합 대화는 마지막 활동 뒤 `worktree_retention_days`(기본 7, 0이면 기간 정리 꺼짐) 동안 worktree를 유지합니다. 프로젝트 **Settings** 탭의 worktree 목록에 **지금 정리** 버튼이 있습니다.
- **새 대화도 프로젝트의 최근 작업 기록을 받습니다.** 새 작업의 시스템 프롬프트에는 프로젝트의 최근 완료·실패 작업 3건이 `[Recent Task History]` 블록으로 들어가므로, 완전히 새 대화도 프로젝트가 이미 처리한 맥락을 이어 받을 수 있습니다. 대화는 각각 따로 나가지만 이 블록은 프로젝트 단위입니다. 빼려면 **Settings → 공통** 탭의 Prompt Injection 절에서 **Task History** 토글을 끄면 됩니다(설정 키 `include_task_history`, 기본 켜짐).

같은 프로젝트의 동시 작업은 포트와 데이터베이스에서 부딪힐 수 있으므로, 디스패처가 실행 중인 작업마다 슬롯 번호를 주고, 프로바이더 프로세스·셸 도구·worktree 준비 명령에 환경 변수로 넘깁니다:

- `SHEPHERD_SLOT` — 작업의 프로젝트 슬롯 번호(한 번에 하나만 실행하는 프로젝트는 항상 `0`). 서로 겹치면 안 되는 값에 더해 쓰십시오: `PORT=$((3000 + SHEPHERD_SLOT)) npm run dev`, `createdb "test_$SHEPHERD_SLOT"`, `docker compose -p "app-$SHEPHERD_SLOT" up -d`.
- `SHEPHERD_TASK_ID`, `SHEPHERD_THREAD_ID` — 실행의 큐 작업 번호와 대화 번호.
- `SHEPHERD_PROJECT_DIR` — 원래 프로젝트 폴더. `SHEPHERD_WORKTREE` — worktree에서 실행 중이면 그 폴더, 아니면 비어 있음.

병렬 수 2 이상인 프로젝트의 작업에는 시스템 프롬프트에 포트·DB 이름에 `SHEPHERD_SLOT`을 더하라는 짧은 안내가 들어갑니다.

준비 단계 예시 세 가지는 모두 실제 worktree에서 끝까지 실행해 확인했습니다:

- **Node**(`node_modules/`와 `.env`를 gitignore에 넣고 프로젝트 폴더에 설치해 둔 경우): `[{"kind":"copy","path":".env"}, {"kind":"link","path":"node_modules"}, {"kind":"run","command":"npm run build"}]`. 심링크로 이어 준 `node_modules`는 읽기 전용 빌드에 쓰기에 충분하고, 작업이 패키지를 추가해야 하면 대신 worktree 안에서 설치하게 합니다.
- **Python**: `[{"kind":"copy","path":".env"}, {"kind":"run","command":"python3 -m venv .venv"}, {"kind":"run","command":".venv/bin/pip install -r requirements.txt"}]`.
- **Go**: `[{"kind":"run","command":"go build -o app ."}]`. Go 빌드는 기계의 빌드 캐시를 공유하므로 캐시가 데워 있으면 이 단계가 빠릅니다.

### 작업 변경 내역과 되돌리기

작업 상세 화면은 프롬프트, 요약, 비용과 토큰, 전체 출력, 그리고 **작업이 바꾼 모든 파일**을 파일별 diff와 함께 보여 줍니다. 변경 내역을 패치 파일로 내려받거나 작업을 되돌릴 수 있습니다. 되돌리기는 3-way merge를 쓰므로 작업 뒤에 생긴 수정은 그대로 남습니다. 되돌리기에는 git 2.40 이상이 필요합니다. 스냅숏은 숨은 git ref에 저장되므로, 사용자의 index, HEAD, 커밋 기록은 바뀌지 않습니다. 저장소 묶음 프로젝트에서는 모든 저장소의 변경이 `api/src/a.go` 같은 프로젝트 폴더 기준 경로로 합쳐지고, 저장소마다 자기 스냅숏 ref와 커밋 범위를 가지며, 되돌리기는 모든 저장소를 먼저 확인한 뒤 충돌이 없을 때만 적용합니다(충돌 목록은 프로젝트 폴더 기준 경로이고 어느 저장소도 바뀌지 않습니다). 병합 전 되돌리기는 대화의 묶음 폴더를, 병합 뒤 되돌리기는 프로젝트 폴더를 바꿉니다. 되돌린 작업은 **되돌리기 취소**로 다시 되돌릴 수 있습니다. 묶음 저장소 폴더가 없어진 경우 시작과 끝 스냅숏의 tree와 HEAD가 같은 저장소는 변경 보기에서 건너뛰고, 작업이 바꾼 저장소가 없어졌으면 남은 저장소의 파일과 함께 변경 보기의 `repositories_missing`에 그 이름을 보여 줍니다. 되돌리기는 시작과 끝 tree가 같은 없어진 저장소는 건너뛰고(작업이 커밋만 해 HEAD만 달라도 건너뜀), 바꾼 저장소가 없어졌으면 그 이름을 알리며 어느 저장소도 바꾸지 않고 거부합니다. 되돌리기 취소는 되돌릴 변경이 있는 없어진 저장소를 같은 방식으로 거부합니다. CLI `task diff`(stderr)와 `task detail`, MCP `get_task_detail`, 매니저 검토 요약은 없어진 저장소 이름을 알리며, `GET /api/tasks/:id/changes/patch`는 남은 저장소의 패치(남은 변경이 없으면 빈 본문)로 200을 돌려줍니다.

![작업 변경 내역](assets/webui-task-changes.png)

### MAGI: 세 모델, 하나의 답

MAGI는 같은 질문을 세 심의자에게 동시에 묻습니다. 심의자마다 다른 페르소나를 씁니다(MELCHIOR-1: 기술적 정밀성, BALTHASAR-2: 안전, CASPER-3: 실용성). 별도의 판정자가 답변을 비교해서 하나의 종합 답변을 씁니다. 합의 수준이 낮으면 익명 토론 라운드를 한 번 더 진행합니다. 심의자마다 다른 백엔드를 쓸 수 있으며, 서로 다른 계열의 모델을 섞는 것을 권장합니다. MAGI는 조언만 합니다. 심의자는 파일을 읽고 브라우저를 쓸 수 있지만, 코드를 고칠 수는 없습니다.

![MAGI Live Output](assets/webui-magi-stream.png)

### 위키

프로젝트마다 아키텍처 메모, 주의할 점, 운영 절차를 담는 마크다운 위키가 있습니다. 에이전트는 작업을 시작하기 전에 관련 문서를 읽고, 작업을 마친 뒤 문서를 추가하거나 고칠 수 있습니다. 그래서 작업 사이에 지식이 이어집니다.

![프로젝트 위키](assets/webui-wiki.png)

### 그 밖의 기능

- **스킬**: 전역 또는 프로젝트별로 재사용하는 프롬프트 템플릿입니다. 에이전트는 필요할 때에만 전체 내용을 읽습니다.
- **알림**: 작업 완료와 실패, 목자 보고를 PWA 웹 푸시와 Discord 웹훅으로 받습니다.
- **양 풀**: `/sheep` 화면(**Settings → 양**에도 있음)에서 양을 만들고 이름(또는 자동 지정)·프로바이더·모델을 정합니다. 양별로 상태와 실행 중인 작업이 표시됩니다. LLM이 이름을 지어 주기도 합니다. 양 이름 변경, 프로바이더·모델 변경, 삭제는 언제든 할 수 있습니다.
- **계정**: 로그인 아이디와 비밀번호는 **Settings → 공통**에서 바꿉니다. 바꾸면 다른 기기의 로그인 세션이 모두 해제됩니다.
- **언어**: Web UI는 한국어로 시작합니다. **Settings → 공통 → Language**에서 English로 바꿀 수 있습니다.

![양 풀](assets/webui-sheep-pool.png)

## 프로바이더

양마다 프로바이더 하나와 선택적인 모델 하나를 씁니다. 한 무리 안에서 여러 프로바이더를 섞어 쓸 수 있고, 양의 프로바이더는 언제든지 바꿀 수 있습니다. 작업은 작업 자체 지정 → 이슈 지정 → 프로젝트 기본값 → 전역 기본값 순서(먼저 정해진 값이 이김)로 프로바이더를 정하고, 그 프로바이더에 맞는 양에서 실행됩니다.

| 프로바이더 | 백엔드 |
|------------|--------|
| `claude` | Claude Code CLI (기본값) |
| `opencode` | OpenCode CLI |
| `pi` | Pi coding agent CLI |
| `grok` | Grok CLI |
| `codex` | OpenAI Codex CLI |
| `antigravity` | Google Antigravity CLI (`agy`) |
| `embedded` | OpenAI 호환 엔드포인트용 내장 에이전트 루프 (llama.cpp, vLLM, Ollama, LM Studio, GitHub Copilot) |
| `magi` | 위 백엔드들을 조합한 세 모델 합의 |

CLI 프로바이더는 각자의 로그인을 사용하므로, Shepherd는 이들의 API 키를 저장하지 않습니다. 임베디드 엔드포인트 추가와 MAGI 구성은 **Settings**에서 합니다.

## 시작하기

프로바이더가 하나 이상 필요합니다(예: `PATH`에 있는 Claude Code CLI 또는 OpenAI 호환 엔드포인트).

작업 변경 내역, 되돌리기, Git 탭, 병렬 작업은 데몬의 `PATH`에 있는 `git`을 실행합니다. 되돌리기와 병렬 작업에는 **git 2.40 이상**이 필요합니다(`git --version`).

Linux, macOS, Windows용 빌드 파일은 [Releases](https://github.com/agurrrrr/shepherd/releases) 페이지에 있습니다. 내려받은 파일은 `sha256sum -c checksums.txt --ignore-missing`으로 확인하고, `shepherd` 바이너리를 `~/.local/bin`에 두십시오([PATH와 설치 디렉터리](#path와-설치-디렉터리) 참고).

소스에서 빌드하려면 **Go 1.25 이상**과 **Node.js 18 이상**이 필요합니다.

```bash
git clone https://github.com/agurrrrr/shepherd.git
cd shepherd
make install            # Web UI와 바이너리를 빌드해서 ~/.local/bin에 복사

shepherd auth setup     # Web UI 로그인 계정 만들기
shepherd serve -d       # 데몬 시작
```

### 더블클릭으로 시작하기

터미널이 필요 없습니다. `shepherd` 파일을 더블클릭하십시오(Windows는 `shepherd.exe`, macOS는 `Shepherd.app`). 그러면 Shepherd가 다음 일을 합니다.

1. 서버가 꺼져 있으면 켭니다.
2. Web UI를 앱(PWA)으로 설치하고 별도의 창으로 엽니다.
3. 앱 메뉴에 Shepherd를 추가합니다. 이 메뉴로 열어도 서버가 켜집니다.

처음 실행하면 계정을 만드는 화면이 나옵니다. 창을 닫아도 서버는 꺼지지 않습니다. 서버를 끄려면 `shepherd serve stop`을 실행하십시오.

| 명령 | 결과 |
|------|------|
| `shepherd app` | 더블클릭과 같습니다 |
| `shepherd app --remove` | 앱 메뉴와 앱 전용 브라우저 프로필을 삭제합니다 |

앱으로 설치하려면 Chrome, Edge, Brave, Chromium, Vivaldi 중 하나가 필요합니다. 없으면 기본 브라우저의 탭으로 엽니다. 파일을 다른 폴더로 옮겼다면 다시 한 번 더블클릭하십시오. 그러면 메뉴가 새 위치로 바뀝니다. Linux의 일부 파일 관리자는 더블클릭으로 프로그램을 실행하지 않습니다. 이때는 `shepherd app`을 한 번 실행하고, 그 뒤에는 앱 메뉴를 쓰십시오. 다른 명령은 모두 전과 같습니다.

### 첫 프로젝트

`http://localhost:8585`를 열고 로그인한 뒤, 첫 프로젝트를 다음 순서로 설정합니다.

1. **Settings → 양**(또는 `/sheep`)에서 양을 만듭니다. 이름(비우면 LLM이 지정)·프로바이더·모델을 고릅니다. 양은 공유 풀이며, 프로젝트를 추가한다고 양이 생기지는 않습니다.
2. **Projects → Add project**에서 프로젝트 폴더를 추가합니다.
3. 프로젝트를 열고 **Live Output**에서 첫 작업을 보냅니다. 프로바이더가 맞는 쉬는 양이 실행합니다.

같은 흐름을 CLI에서도 할 수 있습니다.

```bash
shepherd spawn --provider claude          # 풀에 양 만들기
shepherd project add myapp ~/myapp        # 프로젝트 폴더 등록
shepherd queue add myapp "Add a README"   # 첫 작업 대기 등록; 쉬는 양이 실행
```

설정은 `~/.shepherd/config.yaml`에, 작업 데이터베이스는 `~/.shepherd/shepherd.db`에 저장됩니다. 거의 모든 옵션을 **Settings** 화면에서 바꿀 수 있습니다. 파일 업로드 한 개의 크기는 기본 10MB이며, **Settings → 공통 → Max Upload Size**에서 새 제한을 지정하십시오. 셸(bash) 명령의 기본 실행 한도는 10분이고, **Settings → 공통 → Bash 도구 타임아웃**에서 새 값을 지정할 수 있습니다. 외부 네트워크에서 접속하려면 데몬 앞에 HTTPS 리버스 프록시를 두십시오. 프록시가 허용하는 본문 크기도 업로드 제한과 같은 값으로 맞춰 주십시오.

Shepherd는 MCP 서버(`shepherd mcp`)로도 동작합니다. 이 서버는 에이전트에게 이슈, 위키, 작업 기록, 스킬, 브라우저 자동화 도구를 제공합니다.

## 서비스로 실행하기 (systemd)

데몬을 계속 실행하는 권장 방법은 **systemd 사용자 유닛**입니다. 이 방법은 `sudo`가 필요 없고, 잔류(linger)를 켜면 로그아웃 뒤에도 데몬이 유지됩니다. 저장소의 `deploy/shepherd.service`가 이 방법용입니다.

```bash
mkdir -p ~/.config/systemd/user
cp deploy/shepherd.service ~/.config/systemd/user/shepherd.service
systemctl --user daemon-reload
systemctl --user enable --now shepherd
loginctl enable-linger $USER   # 로그아웃 뒤에도 데몬 유지 (선택)
```

`deploy/shepherd.system.service`는 선택용 **시스템 유닛**입니다. 이 유닛은 지정한 한 사용자로 부팅 시에 시작합니다. 이런 동작이 필요할 때만 쓰고, 먼저 유닛 안의 `User=`와 `PATH`를 본인 계정에 맞게 고치십시오. 이 방법에는 `sudo`가 필요합니다.

두 유닛 모두 `serve -d`가 아니라 `serve-foreground`를 실행합니다. systemd 아래에서는 프로세스가 포그라운드에 남아야 `Restart=`가 동작합니다. `serve -d`는 분리된 자식 프로세스를 만들기 때문에, systemd가 그 자식을 추적할 수 없습니다.

### PATH와 설치 디렉터리

설치 디렉터리는 `make install`과 `install.sh`가 설치하는 `$HOME/.local/bin`으로 정하고, 이 디렉터리를 PATH **앞에** 두십시오.

```bash
export PATH="$HOME/.local/bin:$PATH"
```

앞에 두는 이유는 셸과 systemd가 방금 설치한 바이너리를 해석하게 하기 위해서입니다. 이렇게 하지 않으면 다른 위치에 남아 있던 오래된 사본(예: 낡은 `/usr/local/bin/shepherd`)이 해석됩니다. systemd 유닛은 셸 로그인 프로필을 읽지 않으므로, 유닛 파일 자체에도 `~/.local/bin`을 포함하는 `PATH`를 지정해야 합니다. 이 값이 없으면 데몬이 `~/.local/bin`에 설치된 `claude`, `grok` 같은 프로바이더 CLI를 찾지 못해서, 작업이 `exec: "claude": executable file not found in $PATH` 오류로 실패합니다. 동봉된 유닛에는 이미 이 PATH가 들어 있습니다.

mise, asdf, nvm 같은 버전 관리 도구로 프로바이더 CLI를 설치한 경우, CLI가 `~/.local/bin`이 아니라 shim 디렉터리(예: `~/.local/share/mise/shims`)에 놓일 수 있습니다. 동봉된 유닛의 PATH에는 그 shim 디렉터리가 들어 있지 않으므로, 데몬은 여전히 `claude`를 찾지 못합니다. 설치한 유닛의 `Environment=PATH=`에 자기 shim 디렉터리를 추가하십시오. 실행 중인 유닛이 실제로 쓰는 PATH와 자기 셸의 해석 위치를 비교하려면 다음을 실행합니다:

```bash
systemctl --user cat shepherd              # 적용된 유닛 파일 (Environment=PATH= 확인)
systemctl --user show-environment          # systemd 매니저가 서비스에 전달하는 환경
command -v claude                          # 내 셸이 CLI를 해석하는 위치 (위 PATH와 비교)
```

`command -v claude`가 가리키는 디렉터리가 유닛의 `Environment=PATH=`에 없으면, 그 디렉터리를 유닛에 추가하고 `systemctl --user daemon-reload && systemctl --user restart shepherd`를 실행하십시오(진행 중인 작업이 없을 때만 재시작합니다).

### 실행 중인 바이너리 확인하기

설치 뒤에 데몬을 재시작하기 전에, 실행 중인 프로세스가 방금 빌드한 바이너리인지 확인하십시오. 새 바이너리를 설치해도 오래된 데몬은 계속 서비스됩니다.

```bash
shepherd --version                     # PATH에 있는 바이너리의 버전과 빌드 시각
readlink -f "$(command -v shepherd)"   # 그 바이너리의 절대 경로
# systemd가 관리하는 데몬이면, 유닛이 실제로 무엇을 실행하는지 확인합니다:
systemctl --user cat shepherd 2>/dev/null || systemctl cat shepherd
```

`shepherd --version`이 오래된 빌드 시각을 보이거나, 해석된 경로가 `$HOME/.local/bin/shepherd`가 아니면, 다른 사본이 실행 중인 것입니다. 데몬은 모든 에이전트 세션의 부모이므로, 재시작하면 진행 중인 작업이 종료됩니다. 진행 중인 작업이 없을 때만 데몬을 재시작하십시오.

## 업그레이드

바이너리를 바꾸기 전에 데몬을 멈추고, 바꾼 뒤에 다시 시작하십시오. 데이터베이스는 새 버전을 처음 시작할 때 마이그레이션됩니다.

### 0.4.5에서 0.5.0으로

0.5.0에서는 프로젝트마다 양 하나가 붙는 구조 대신 양이 공유 풀이 됩니다. 양을 미리 만들 필요는 없습니다. 0.5.0을 처음 시작하면 데이터베이스가 마이그레이션되고 기존 양은 그대로 남습니다.

1. 데몬을 멈추고(`shepherd serve stop` 또는 `systemctl --user stop shepherd`) 데이터베이스를 백업합니다. `shepherd.db*` 파일을 모두 복사하십시오. 0.4.5는 최근 기록을 `shepherd.db-wal`에 남겨 둘 수 있어서, `shepherd.db`만 복사하면 마지막 작업이 빠질 수 있습니다.

   ```bash
   mkdir -p ~/shepherd-backup-0.4.5
   cp -p ~/.shepherd/shepherd.db* ~/shepherd-backup-0.4.5/
   ```

2. 0.5.0을 설치하고(릴리스 바이너리 또는 소스에서 `make install`) 데몬을 시작합니다. 첫 시작에서 데이터베이스가 마이그레이션되고, 그 뒤의 시작에서는 바뀌는 것이 없습니다. `shepherd --version`과 `curl -s http://localhost:8585/api/health`가 모두 0.5.0을 보여야 합니다.

마이그레이션이 유지하는 것과 바꾸는 것:

- 양은 이름, 프로바이더, 상태, 작업 기록을 유지하고 풀에 들어갑니다. 0.4.5의 양에는 모델이 없었으므로 모델은 비어 있습니다. 필요하면 **Settings → 양**에서 정하십시오.
- 프로젝트의 기본 프로바이더는 그 프로젝트에 연결돼 있던 양의 프로바이더가 됩니다. 그래서 새 작업도 예전과 같은 종류의 양이 실행합니다.
- 프로젝트마다 기본 대화가 생깁니다. 기존 작업은 이 대화에 들어가고, 마지막 작업의 프로바이더 세션을 이어 씁니다.
- 새 기능은 저절로 켜지지 않습니다. 병렬 수는 1, worktree 준비 단계는 빈 상태로 남으므로 프로젝트는 전과 같이 동작합니다.
- 양이 더는 프로젝트에 묶이지 않으므로 `shepherd project assign`과 `shepherd project unassign`은 없어졌습니다.

0.4.5로 되돌리려면 데몬을 멈추고, 지금의 `~/.shepherd/shepherd.db*` 파일을 지운 뒤 백업 파일을 다시 복사하고 0.4.5를 시작하십시오. 업그레이드 뒤에 실행한 작업은 사라집니다. 백업 대신 업그레이드된 데이터베이스를 0.4.5로 열면 기동은 되지만, 어느 프로젝트에도 양이 연결돼 있지 않아서 프로젝트마다 `shepherd project assign <프로젝트> <양>`을 실행하기 전까지 작업이 거부됩니다. 또 0.4.5가 양의 모델과 작업의 병합 기록을 지웁니다. 자세한 내용은 [CHANGELOG.md](CHANGELOG.md)를 참고하십시오.

## 개발

```bash
go build ./... && go test ./...
cd web && npm install && npm run dev    # Web UI 개발 서버
```

[CONTRIBUTING.md](CONTRIBUTING.md)와 [ARCHITECTURE.md](ARCHITECTURE.md)를 참고하십시오.

## 라이선스

MIT. [LICENSE](LICENSE)를 참고하십시오.

---

> ***"여호와는 나의 목자시니 내게 부족함이 없으리로다."*** (시편 23:1)
