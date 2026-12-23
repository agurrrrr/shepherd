package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/discord"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/manager"
	"github.com/agurrrrr/shepherd/internal/project"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/skill"
	"github.com/agurrrrr/shepherd/internal/taskchanges"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// registerCoreTools registers task / status / skill / wiki / issue handlers
// that talk to the shepherd database in-process.
//
// Used by both NewServer (daemon) and NewClient (stdio child). NewClient then
// overwrites DB-mutating tools via registerDBWriteForwarders so sandboxed
// hosts do not open ~/.shepherd for write (see browser_proxy.go).
func (s *Server) registerCoreTools() {
	s.tools["task_start"] = handleTaskStart
	s.tools["task_complete"] = handleTaskComplete
	s.tools["task_error"] = handleTaskError
	s.tools["get_history"] = handleGetHistory
	s.tools["get_task_detail"] = handleGetTaskDetail
	s.tools["get_status"] = handleGetStatus
	s.tools["skill_load"] = handleSkillLoad
	s.registerWikiTools()
	s.registerIssueTools()
	s.registerShepherdTools()
}

// registerTools registers every tool in-process — daemon use only, since
// browser handlers manage live chrome processes that must outlive the call
// and DB-write tools must run where SQLite is writable.
func (s *Server) registerTools() {
	s.registerCoreTools()
	if !s.minimal {
		s.registerBrowserTools()
	}
}

// InitForTools initializes config and DB for tool handlers
func InitForTools() error {
	if err := config.Init(); err != nil {
		return fmt.Errorf("설정 초기화 실패: %w", err)
	}
	if err := db.Init(); err != nil {
		return fmt.Errorf("데이터베이스 초기화 실패: %w", err)
	}
	return nil
}

func handleTaskStart(args map[string]interface{}) (string, error) {
	sheepName, _ := args["sheep_name"].(string)
	projectName, _ := args["project_name"].(string)
	prompt, _ := args["prompt"].(string)

	if projectName == "" || prompt == "" {
		return "", fmt.Errorf("project_name, prompt 모두 필요합니다")
	}

	// 프로젝트 조회
	proj, err := project.Get(projectName)
	if err != nil {
		return "", err
	}

	// sheep_name이 있으면 그 양만 실행한다. 없으면 processor가 조건에 맞는
	// 쉬는 양을 골라 배정한다.
	sheepID := 0
	assignee := "자동 배정"
	if sheepName != "" {
		sheep, err := worker.Get(sheepName)
		if err != nil {
			return "", err
		}
		sheepID = sheep.ID
		assignee = sheepName
	}

	// thread_id가 있으면 그 대화에, 없으면 프로젝트의 기본 대화에 넣는다.
	var sel queue.ThreadSel
	if v, ok := argValue(args, "thread_id"); ok {
		n, parsed := parseIntArg(v)
		if !parsed || n <= 0 {
			return "", fmt.Errorf("thread_id를 해석할 수 없습니다: %v (양의 정수여야 합니다)", v)
		}
		sel.ThreadID = n
	}

	// 작업 생성 (pending 상태로 큐에 추가)
	// StartTask를 호출하지 않음 - Processor가 pending 작업을 찾아서 실행함
	task, err := queue.CreateTask(prompt, sheepID, proj.ID, sel)
	if err != nil {
		return "", err
	}

	// 대기중인 작업 수 확인
	pendingCount, _ := queue.CountPendingTasksByProject(proj.ID)

	if pendingCount > 1 {
		return fmt.Sprintf("작업 #%d 대기열에 추가됨 (양: %s, 프로젝트: %s, 대기: %d개)", task.ID, assignee, projectName, pendingCount), nil
	}
	return fmt.Sprintf("작업 #%d 큐에 추가됨 (양: %s, 프로젝트: %s)", task.ID, assignee, projectName), nil
}

// Completion notifiers, run in a goroutine after the DB write. Package vars
// so tests can swap them for synchronous recorders: the real ones query the
// DB after the handler returns, when a test's in-memory client may be gone.
var (
	announceTaskComplete = manager.AnnounceTaskComplete
	announceTaskFail     = sendTaskFailNotice
)

// checkTaskFinishTarget guards task_complete / task_error (#722). Embedded
// sheep do not always know their own task id and guess it from get_status or
// get_history. A wrong guess used to overwrite another project's finished
// task: its summary, completed_at, the linked issue's shepherd review, and a
// Discord notice.
//
//  1. Caller check: when the call carries the caller task id (embedded
//     dispatch, SHEPHERD_TASK_ID in a `shepherd mcp` child), task_id must be
//     that id. Caller 0 (CLI, user, providers that cannot pass the id) skips
//     this check.
//  2. Status check: the target must be pending or running. This guard lives
//     here and NOT in queue.CompleteTaskWithTokens / FailTaskWithOutput: the
//     processor writes the final output and tokens to its own task after the
//     sheep already called task_complete (status completed), and that write
//     must keep working.
func checkTaskFinishTarget(taskID int, args map[string]interface{}) error {
	if caller := callerTaskIDOrEnv(args); caller > 0 && caller != taskID {
		return fmt.Errorf("작업 #%d은 이 호출의 작업(#%d)이 아닙니다. task_id=%d을 쓰십시오", taskID, caller, caller)
	}

	t, err := queue.GetTask(taskID)
	if err != nil {
		return err
	}
	if t.Status != task.StatusPending && t.Status != task.StatusRunning {
		return fmt.Errorf("작업 #%d은 이미 끝난 작업입니다(상태: %s). 끝난 작업의 결과는 바꿀 수 없습니다", taskID, t.Status)
	}
	return nil
}

func handleTaskComplete(args map[string]interface{}) (string, error) {
	taskID, err := requireTaskID(args)
	if err != nil {
		return "", err
	}
	if err := checkTaskFinishTarget(taskID, args); err != nil {
		return "", err
	}

	summary, _ := args["summary"].(string)
	filesStr, _ := args["files_modified"].(string)

	var filesModified []string
	if filesStr != "" {
		for _, f := range strings.Split(filesStr, ",") {
			f = strings.TrimSpace(f)
			if f != "" {
				filesModified = append(filesModified, f)
			}
		}
	}

	if err := queue.CompleteTask(taskID, summary, filesModified); err != nil {
		return "", err
	}

	// Discord + Web Push notification. Shepherd tasks report as "목자 보고"
	// and watched-issue completions can be muted (#602). The MCP path uses
	// the shared announce entry point so both completion routes agree.
	sheepName, projectName := "-", "-"
	if t, err := queue.GetTask(taskID); err == nil {
		if t.Edges.Sheep != nil {
			sheepName = t.Edges.Sheep.Name
		}
		if t.Edges.Project != nil {
			projectName = t.Edges.Project.Name
		}
	}
	go announceTaskComplete(taskID, sheepName, projectName, summary)

	return fmt.Sprintf("작업 #%d 완료됨", taskID), nil
}

func handleTaskError(args map[string]interface{}) (string, error) {
	taskID, err := requireTaskID(args)
	if err != nil {
		return "", err
	}
	if err := checkTaskFinishTarget(taskID, args); err != nil {
		return "", err
	}

	errMsg, _ := args["error"].(string)
	if errMsg == "" {
		errMsg = "Unknown error"
	}

	if err := queue.FailTask(taskID, errMsg); err != nil {
		return "", err
	}

	go announceTaskFail(taskID, errMsg)

	return fmt.Sprintf("작업 #%d 실패 기록됨", taskID), nil
}

// sendTaskFailNotice sends the Discord failure notice for a task_error call.
func sendTaskFailNotice(taskID int, errMsg string) {
	t, err := queue.GetTask(taskID)
	if err != nil {
		return
	}
	sheepName := "-"
	if t.Edges.Sheep != nil {
		sheepName = t.Edges.Sheep.Name
	}
	projectName := "-"
	if t.Edges.Project != nil {
		projectName = t.Edges.Project.Name
	}
	discord.NewTaskNotifier().SendTaskFail(taskID, sheepName, projectName, errMsg)
}

func handleGetHistory(args map[string]interface{}) (string, error) {
	projectName, _ := args["project_name"].(string)
	if projectName == "" {
		return "", fmt.Errorf("project_name이 필요합니다")
	}

	if _, err := project.Get(projectName); err != nil {
		return "", fmt.Errorf("project '%s' is not registered — register it first with `shepherd project add %s <absolute-path>` (or `shepherd init` from inside the directory). Empty history alone does not imply registration", projectName, projectName)
	}

	limit := toInt(args["limit"])
	if limit <= 0 {
		limit = 10
	}

	all, err := queue.ListTasksByProject(projectName)
	if err != nil {
		return "", err
	}

	tasks, inProgress := filterFinishedTasks(all)

	if len(tasks) == 0 {
		if inProgress > 0 {
			return fmt.Sprintf("프로젝트 '%s'에 완료된 작업 기록이 없습니다 (진행 중 %d건은 제외 — get_status로 확인)", projectName, inProgress), nil
		}
		return fmt.Sprintf("프로젝트 '%s'에 작업 기록이 없습니다", projectName), nil
	}

	// 제한 적용
	if len(tasks) > limit {
		tasks = tasks[:limit]
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("프로젝트 '%s' 히스토리 (끝난 작업 최근 %d건 — 진행 중 작업은 제외):\n\n", projectName, len(tasks)))

	for _, t := range tasks {
		status := queue.StatusToKorean(t.Status)
		sheepName := "-"
		if t.Edges.Sheep != nil {
			sheepName = t.Edges.Sheep.Name
		}

		sb.WriteString(fmt.Sprintf("#%d [%s] %s - %s\n", t.ID, status, t.CreatedAt.Format("01/02 15:04"), sheepName))
		sb.WriteString(fmt.Sprintf("  요청: %s\n", truncateString(t.Prompt, 50)))
		summary := truncateString(t.Summary, 50)
		if summary != "" {
			sb.WriteString(fmt.Sprintf("  결과: %s\n", summary))
		}
		sb.WriteString("\n")
	}

	return sb.String(), nil
}

// filterFinishedTasks drops pending/running tasks from a history listing and
// returns the remaining finished ones plus the number dropped.
//
// A history query is almost always made by the currently running task itself,
// so leaving that row in the listing makes the caller read its own task as a
// separate in-flight job — weaker models then try to "continue" it or report
// it as someone else's work. The prompt-injected [Recent Task History] block
// (internal/worker/interactive.go) already filters to completed/failed for the
// same reason; this keeps the tool consistent with it. Live state belongs to
// get_status.
func filterFinishedTasks(all []*ent.Task) ([]*ent.Task, int) {
	finished := make([]*ent.Task, 0, len(all))
	inProgress := 0
	for _, t := range all {
		if t.Status == task.StatusPending || t.Status == task.StatusRunning {
			inProgress++
			continue
		}
		finished = append(finished, t)
	}
	return finished, inProgress
}

func handleGetTaskDetail(args map[string]interface{}) (string, error) {
	taskID, err := requireTaskID(args)
	if err != nil {
		return "", err
	}

	t, err := queue.GetTask(taskID)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sheepName := "-"
	if t.Edges.Sheep != nil {
		sheepName = t.Edges.Sheep.Name
	}
	projectName := "-"
	if t.Edges.Project != nil {
		projectName = t.Edges.Project.Name
	}

	sb.WriteString(fmt.Sprintf("=== 작업 #%d ===\n", t.ID))
	sb.WriteString(fmt.Sprintf("상태: %s\n", queue.StatusToKorean(t.Status)))
	sb.WriteString(fmt.Sprintf("양: %s\n", sheepName))
	sb.WriteString(fmt.Sprintf("프로젝트: %s\n", projectName))
	sb.WriteString(fmt.Sprintf("생성: %s\n", t.CreatedAt.Format("2006-01-02 15:04:05")))
	if !t.StartedAt.IsZero() {
		sb.WriteString(fmt.Sprintf("시작: %s\n", t.StartedAt.Format("2006-01-02 15:04:05")))
	}
	if !t.CompletedAt.IsZero() {
		sb.WriteString(fmt.Sprintf("완료: %s\n", t.CompletedAt.Format("2006-01-02 15:04:05")))
	}
	if t.CostUsd > 0 {
		sb.WriteString(fmt.Sprintf("비용: $%.4f\n", t.CostUsd))
	}
	totalTokens := t.PromptTokens + t.CompletionTokens
	if totalTokens > 0 {
		sb.WriteString(fmt.Sprintf("토큰: %d (입력 %d + 출력 %d)\n", totalTokens, t.PromptTokens, t.CompletionTokens))
	}

	sb.WriteString("\n--- 요청 ---\n")
	sb.WriteString(sanitizeString(t.Prompt))
	sb.WriteString("\n")

	if t.Summary != "" {
		summary := sanitizeString(t.Summary)
		if summary != "" {
			sb.WriteString("\n--- 결과 요약 ---\n")
			sb.WriteString(summary)
			sb.WriteString("\n")
		}
	}

	if t.Error != "" {
		errMsg := sanitizeString(t.Error)
		if errMsg != "" {
			sb.WriteString("\n--- 에러 ---\n")
			sb.WriteString(errMsg)
			sb.WriteString("\n")
		}
	}

	if len(t.FilesModified) > 0 {
		sb.WriteString("\n--- 수정된 파일 ---\n")
		for _, f := range t.FilesModified {
			sb.WriteString(fmt.Sprintf("  - %s\n", f))
		}
	}

	writeCheckpointChanges(&sb, t)

	output := t.Output
	if t.Status == task.StatusRunning && t.Edges.Sheep != nil {
		output = worker.MergeRunningOutput(t.Edges.Sheep.Name, t.ID, t.Output)
	}
	if len(output) > 0 {
		sb.WriteString("\n--- 출력 로그 ---\n")
		sb.WriteString(strings.Join(output, "\n"))
		sb.WriteString("\n")
	}

	return sb.String(), nil
}

// writeCheckpointChanges adds the checkpoint change summary to a task detail
// response. It is omitted entirely when no end snapshot is available so old
// tasks keep the previous output shape.
func writeCheckpointChanges(sb *strings.Builder, t *ent.Task) {
	cs := taskchanges.Build(context.Background(), t, false)
	if !cs.Available {
		return
	}

	sb.WriteString("\n--- 변경 통계 (체크포인트) ---\n")
	if len(cs.RepositoriesMissing) > 0 {
		sb.WriteString(fmt.Sprintf("  저장소를 찾을 수 없어 변경 사항을 보여 주지 못했습니다: %s\n",
			strings.Join(cs.RepositoriesMissing, ", ")))
	}
	const maxFiles = 100
	shown := 0
	for _, f := range cs.Files {
		if shown == maxFiles {
			break
		}
		switch {
		case f.Binary:
			if f.OldPath != "" {
				sb.WriteString(fmt.Sprintf("  %s binary %s -> %s\n", f.Status, f.OldPath, f.Path))
			} else {
				sb.WriteString(fmt.Sprintf("  %s binary %s\n", f.Status, f.Path))
			}
		case f.OldPath != "":
			sb.WriteString(fmt.Sprintf("  %s +%d -%d %s -> %s\n",
				f.Status, f.Additions, f.Deletions, f.OldPath, f.Path))
		default:
			sb.WriteString(fmt.Sprintf("  %s +%d -%d %s\n",
				f.Status, f.Additions, f.Deletions, f.Path))
		}
		shown++
	}
	if len(cs.Files) > shown {
		sb.WriteString(fmt.Sprintf("  ... 외 %d개\n", len(cs.Files)-shown))
	}
	sb.WriteString(fmt.Sprintf("  합계: %d files, +%d -%d\n",
		len(cs.Files), cs.Additions, cs.Deletions))

	if len(cs.Commits) > 0 {
		sb.WriteString("  작업 중 커밋:\n")
		for _, commit := range cs.Commits {
			short := commit.Hash
			if len(short) > 7 {
				short = short[:7]
			}
			sb.WriteString(fmt.Sprintf("    %s %s\n", short, commit.Subject))
		}
	}
	sb.WriteString(fmt.Sprintf("  전체 diff는 `shepherd task diff %d --patch`로 확인할 수 있습니다.\n", t.ID))
}

func handleGetStatus(args map[string]interface{}) (string, error) {
	var sb strings.Builder

	// 양 현황
	sheepList, err := worker.List()
	if err != nil {
		return "", err
	}
	running, _ := worker.RunningTaskBySheep()

	sb.WriteString("=== 양 현황 ===\n")
	if len(sheepList) == 0 {
		sb.WriteString("  (없음)\n")
	} else {
		for _, s := range sheepList {
			pm := string(s.Provider)
			if s.Model != "" {
				pm += "/" + s.Model
			}
			status := worker.StatusToKorean(s.Status)
			line := fmt.Sprintf("  %s: %s (%s)", s.Name, status, pm)
			if t := running[s.Name]; t != nil {
				projectName := "-"
				if t.Edges.Project != nil {
					projectName = t.Edges.Project.Name
				}
				line += fmt.Sprintf(i18n.T().MCPStatusSheepTaskFmt, t.ID, projectName)
			}
			sb.WriteString(line + "\n")
		}
	}

	// 프로젝트 현황
	projects, err := project.List()
	if err != nil {
		return "", err
	}
	projectSheep, _ := queue.ProjectSheepNames()

	sb.WriteString("\n=== 프로젝트 현황 ===\n")
	if len(projects) == 0 {
		sb.WriteString("  (없음)\n")
	} else {
		for _, p := range projects {
			defaults := p.DefaultProvider
			if p.DefaultModel != "" {
				defaults += "/" + p.DefaultModel
			}
			if defaults == "" {
				defaults = "-"
			}
			sheepName := projectSheep[p.ID]
			if sheepName == "" {
				sheepName = "-"
			}
			sb.WriteString(fmt.Sprintf(i18n.T().MCPStatusProjectFmt,
				p.Name, p.Path, defaults, sheepName))
		}
	}

	// 작업 현황
	counts, err := queue.CountByStatus()
	if err != nil {
		return "", err
	}

	sb.WriteString("\n=== 작업 현황 ===\n")
	sb.WriteString(fmt.Sprintf("  대기: %d, 진행중: %d, 완료: %d, 실패: %d, 중단: %d\n",
		counts[task.StatusPending], counts[task.StatusRunning], counts[task.StatusCompleted], counts[task.StatusFailed], counts[task.StatusStopped]))

	return sb.String(), nil
}

// sanitizeString removes control characters and null bytes that can corrupt
// LLM context. Binary data in task summaries (e.g. from crashed/failed tasks)
// causes models to emit immediate EOS tokens, producing empty responses.
// U+FFFD (replacement char) is also stripped because it appears in corrupted
// UTF-8 sequences and adds no semantic value.
//
// If sanitization removes more than half the original runes, the string is
// considered binary garbage and returned as empty — scattered printable chars
// from a binary blob (e.g. "Y+" from 780 bytes of null/control data) are
// meaningless and still confuse the model.
func sanitizeString(s string) string {
	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(runes))
	for _, r := range runes {
		if r == '\x00' || r == '\uFFFD' {
			continue
		}
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return ""
	}
	// If we removed more than half the original, treat as binary garbage.
	if len(out) < len(runes)/2 {
		return ""
	}
	return out
}

func truncateString(s string, maxLen int) string {
	s = sanitizeString(s)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	s = lines[0]
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

func handleSkillLoad(args map[string]interface{}) (string, error) {
	skillName, _ := args["skill_name"].(string)
	if skillName == "" {
		return "", fmt.Errorf("skill_name is required")
	}

	// Search all skills by name
	skills, err := skill.ListAll()
	if err != nil {
		return "", fmt.Errorf("failed to list skills: %w", err)
	}

	for _, sk := range skills {
		if sk.Name == skillName {
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("# %s\n", sk.Name))
			if sk.Description != "" {
				sb.WriteString(fmt.Sprintf("Description: %s\n", sk.Description))
			}
			if sk.Effort != "" {
				sb.WriteString(fmt.Sprintf("Effort: %s\n", sk.Effort))
			}
			if sk.MaxTurns > 0 {
				sb.WriteString(fmt.Sprintf("Max turns: %d\n", sk.MaxTurns))
			}
			if len(sk.DisallowedTools) > 0 {
				sb.WriteString(fmt.Sprintf("Disallowed tools: %s\n", strings.Join(sk.DisallowedTools, ", ")))
			}
			sb.WriteString("\n")
			sb.WriteString(sk.Content)
			return sb.String(), nil
		}
	}

	// List available skills for better error message
	var names []string
	for _, sk := range skills {
		names = append(names, sk.Name)
	}
	return "", fmt.Errorf("skill '%s' not found. Available skills: %s", skillName, strings.Join(names, ", "))
}
