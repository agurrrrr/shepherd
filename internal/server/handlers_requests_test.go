package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/gofiber/fiber/v2"
	_ "modernc.org/sqlite"

	"github.com/agurrrrr/shepherd/ent"
	entIssue "github.com/agurrrrr/shepherd/ent/issue"
	"github.com/agurrrrr/shepherd/ent/sheep"
	entreq "github.com/agurrrrr/shepherd/ent/shepherdrequest"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/manager"
	"github.com/agurrrrr/shepherd/internal/names"
	"github.com/spf13/viper"
)

// Shepherd request API (#601): the panel's list plus approve/reject, and the
// autonomy fields on GET /api/shepherd/config and /api/shepherd/status.

// withRequestTestEnv is withShepherdTestEnv + the raw-handle swap (same DB as
// the ent client): ApproveShepherdRequest wakes the shepherd through
// queue.AppendToPendingReviewTaskPrompt, which runs raw SQL.
func withRequestTestEnv(t *testing.T) *ent.Client {
	t.Helper()

	sqlDB, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", sqlDB)))
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	prevClient := db.ReplaceClient(client)
	prevRaw := db.ReplaceRawDB(sqlDB)
	t.Cleanup(func() {
		db.ReplaceClient(prevClient)
		db.ReplaceRawDB(prevRaw)
		client.Close()
	})

	viper.Reset()
	t.Cleanup(viper.Reset)
	for _, p := range []string{"claude", "opencode", "pi", "grok", "embedded", "magi"} {
		viper.SetDefault("provider_enabled_"+p, true)
	}

	orig := persistConfig
	persistConfig = func(values map[string]interface{}) error {
		for k, v := range values {
			viper.Set(k, v)
		}
		return nil
	}
	t.Cleanup(func() { persistConfig = orig })

	return client
}

func requestsApp(t *testing.T) *fiber.App {
	t.Helper()
	s := &Server{hub: NewSSEHub()}
	app := fiber.New()
	app.Get("/api/shepherd/requests", s.handleListShepherdRequests)
	app.Post("/api/shepherd/requests/:id/approve", s.handleApproveShepherdRequest)
	app.Post("/api/shepherd/requests/:id/reject", s.handleRejectShepherdRequest)
	return app
}

// dropIssueActiveIndex simulates a pre-#627 database: the partial unique index
// task_issue_tasks (at most one pending/running task per issue) did not exist
// yet, so legacy rows can already hold queued duplicates. The #626 cancel guard
// must still protect such issues.
func dropIssueActiveIndex(t *testing.T) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("reopen shared db: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`DROP INDEX IF EXISTS task_issue_tasks`); err != nil {
		t.Fatalf("drop partial unique index: %v", err)
	}
}

func shepherdReviewTasks(t *testing.T) []*ent.Task {
	t.Helper()
	ts, err := db.Client().Task.Query().
		Where(entTask.ShepherdKindEQ(manager.KindReview)).
		All(context.Background())
	if err != nil {
		t.Fatalf("query review tasks: %v", err)
	}
	return ts
}

// ---- list ------------------------------------------------------------------

func TestListShepherdRequestsDefaultPending(t *testing.T) {
	withRequestTestEnv(t)
	app := requestsApp(t)

	// Two pending + one decided (rejected directly through the manager layer).
	r1, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "승인 대기 1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "승인 대기 2", 0); err != nil {
		t.Fatal(err)
	}
	r3, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "이미 거절됨", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.RejectShepherdRequest(r3.ID, "동의할 수 없습니다"); err != nil {
		t.Fatal(err)
	}

	code, out := getJSON(t, app, "/api/shepherd/requests")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %v", code, out)
	}
	data := out["data"].(map[string]any)
	reqs := data["requests"].([]any)
	if data["count"] != 2.0 || len(reqs) != 2 {
		t.Fatalf("default must list only pending: %v", data)
	}
	// Newest first: r1 is the OLDEST pending row → last in the list.
	first := reqs[0].(map[string]any)
	if int(first["id"].(float64)) == r1.ID {
		t.Errorf("list must be newest-first, got %v", reqs)
	}

	code, out = getJSON(t, app, "/api/shepherd/requests?status=all")
	if code != http.StatusOK || out["data"].(map[string]any)["count"] != 3.0 {
		t.Fatalf("status=all must include decided rows: %d %v", code, out)
	}

	code, out = getJSON(t, app, "/api/shepherd/requests?status=rejected")
	if code != http.StatusOK {
		t.Fatalf("status=rejected: %d %v", code, out)
	}
	rej := out["data"].(map[string]any)["requests"].([]any)
	if len(rej) != 1 {
		t.Fatalf("want one rejected row: %v", rej)
	}
	row := rej[0].(map[string]any)
	if row["result"] != "동의할 수 없습니다" {
		t.Errorf("rejection note must be stored in result: %v", row["result"])
	}
}

// ---- approve: kind actions --------------------------------------------------

func TestApproveOtherRequestRecordsOnly(t *testing.T) {
	withRequestTestEnv(t)
	app := requestsApp(t)

	rec, err := manager.CreateShepherdRequest(manager.RequestOther, "bori", 0, "확인해 주세요", 0)
	if err != nil {
		t.Fatal(err)
	}

	code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil)
	if code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, out)
	}
	row := out["data"].(map[string]any)["request"].(map[string]any)
	if row["status"] != manager.RequestApproved {
		t.Errorf("status = %v, want approved", row["status"])
	}
	if row["result"] != i18n.T().Requests.OtherApproved {
		t.Errorf("other must record a no-action result: %v", row["result"])
	}
	if row["decided_at"] == nil {
		t.Error("decided_at must be set")
	}

	// The decision wakes the shepherd with a review task.
	revs := shepherdReviewTasks(t)
	if len(revs) != 1 {
		t.Fatalf("approval must enqueue one review task, got %d", len(revs))
	}
	prompt := revs[0].Prompt
	for _, needle := range []string{"[Shepherd request decision]", "기타", "approved", "확인해 주세요"} {
		if !strings.Contains(prompt, needle) {
			t.Errorf("review prompt missing %q:\n%s", needle, prompt)
		}
	}

	// A second approve is a conflict — the row is already decided.
	code, out = postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil)
	if code != http.StatusConflict {
		t.Fatalf("re-approve: status = %d, want 409 (%v)", code, out)
	}

	// Unknown ids are 404.
	code, _ = postJSON(t, app, "/api/shepherd/requests/99999/approve", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown id: status = %d, want 404", code)
	}
}

func TestApproveStopTaskFailureLandsInResult(t *testing.T) {
	withRequestTestEnv(t)
	app := requestsApp(t)

	// A nonexistent task: the stop action fails softly into `result`, the
	// approval still counts as decided (a stale row must not wedge the panel).
	rec, err := manager.CreateShepherdRequest(manager.RequestStopTask, "", 999999, "멈춰 주세요", 0)
	if err != nil {
		t.Fatal(err)
	}

	code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil)
	if code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, out)
	}
	row := out["data"].(map[string]any)["request"].(map[string]any)
	if row["status"] != manager.RequestApproved {
		t.Fatalf("status = %v, want approved even when the target vanished", row["status"])
	}
	if !strings.Contains(row["result"].(string), "작업 중지 실패") || !strings.Contains(row["result"].(string), "not found") {
		t.Errorf("stop failure must land in result: %v", row["result"])
	}
	if len(shepherdReviewTasks(t)) != 1 {
		t.Error("the shepherd must still be woken with the failure outcome")
	}
}

// TestApproveStopTaskPendingCancels pins #626 cause 1: a stop_task approval
// whose target is still queued must go through the daemon's cancel path
// (queue.CancelPendingTask, the same one POST /api/tasks/:id/cancel uses) and
// record a success phrase. Before #626 this failed with
// "task #N is not running (status: pending)" and the row stayed queued.
func TestApproveStopTaskPendingCancels(t *testing.T) {
	ctx := context.Background()
	client := withRequestTestEnv(t)
	app := requestsApp(t)

	workerSh := client.Sheep.Create().SetName("양순이").SetProvider(sheep.ProviderClaude).
		SetStatus(sheep.StatusIdle).SaveX(ctx)
	proj := client.Project.Create().SetName("bori").SetPath("/ws/bori").SetSheep(workerSh).SaveX(ctx)
	queued := client.Task.Create().SetPrompt("duplicate in queue").SetStatus(entTask.StatusPending).
		SetSheep(workerSh).SetProject(proj).SaveX(ctx)

	rec, err := manager.CreateShepherdRequest(manager.RequestStopTask, "", queued.ID, "중복 대기 작업이라 취소합니다", 0)
	if err != nil {
		t.Fatal(err)
	}

	code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil)
	if code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, out)
	}
	row := out["data"].(map[string]any)["request"].(map[string]any)
	if row["status"] != manager.RequestApproved {
		t.Fatalf("status = %v, want approved", row["status"])
	}
	if !strings.Contains(row["result"].(string), "대기 취소 완료") {
		t.Errorf("pending target must record the cancel success phrase: %v", row["result"])
	}

	got := client.Task.GetX(ctx, queued.ID)
	if got.Status != entTask.StatusStopped {
		t.Errorf("task status = %s, want stopped (cancelled)", got.Status)
	}
	if got.Error != "cancelled by user" {
		t.Errorf("task error = %q, want the same marker POST /api/tasks/:id/cancel writes", got.Error)
	}
	if len(shepherdReviewTasks(t)) != 1 {
		t.Error("the shepherd must be woken with the cancel outcome")
	}
}

// TestApproveStopTaskPendingKeepsIssueWithLiveSibling pins #626 cause 3 through
// the approval path: cancelling one of two queued duplicates must not mark the
// issue failed while a live sibling remains.
func TestApproveStopTaskPendingKeepsIssueWithLiveSibling(t *testing.T) {
	ctx := context.Background()
	client := withRequestTestEnv(t)
	dropIssueActiveIndex(t) // pre-#627 DB: duplicates could already be queued
	app := requestsApp(t)

	proj := client.Project.Create().SetName("bori").SetPath("/ws/bori").SaveX(ctx)
	iss := client.Issue.Create().SetTitle("duplicate queue").SetStatus("in_progress").
		SetProject(proj).SaveX(ctx)
	first := client.Task.Create().SetPrompt("drop me").SetStatus(entTask.StatusPending).
		SetIssueID(iss.ID).SetProject(proj).SaveX(ctx)
	client.Task.Create().SetPrompt("will run").SetStatus(entTask.StatusPending).
		SetIssueID(iss.ID).SetProject(proj).SaveX(ctx)

	rec, err := manager.CreateShepherdRequest(manager.RequestStopTask, "", first.ID, "중복 취소", 0)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil); code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, out)
	}

	got := client.Issue.GetX(ctx, iss.ID)
	if got.Status != entIssue.StatusInProgress {
		t.Errorf("issue status = %s, want in_progress while a queued sibling remains", got.Status)
	}
}

// TestApproveStopTaskRunningStillUsesStopPath shows the running branch is
// unchanged: it still calls queue.StopTaskByID, not the pending-cancel path.
// No provider process is registered in tests, so the row is an orphan; since
// #12455 StopTaskByID ends such a row instead of failing and leaving it
// running. The stop reason proves which branch ran: the cancel path would
// write "cancelled by user".
func TestApproveStopTaskRunningStillUsesStopPath(t *testing.T) {
	ctx := context.Background()
	client := withRequestTestEnv(t)
	app := requestsApp(t)

	workerSh := client.Sheep.Create().SetName("양순이").SetProvider(sheep.ProviderClaude).
		SetStatus(sheep.StatusIdle).SaveX(ctx)
	live := client.Task.Create().SetPrompt("actually running").SetStatus(entTask.StatusRunning).
		SetSheep(workerSh).SaveX(ctx)

	rec, err := manager.CreateShepherdRequest(manager.RequestStopTask, "", live.ID, "멈춰 주세요", 0)
	if err != nil {
		t.Fatal(err)
	}
	code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil)
	if code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, out)
	}
	row := out["data"].(map[string]any)["request"].(map[string]any)
	result := row["result"].(string)
	if strings.Contains(result, "실패") {
		t.Errorf("stop of an orphan running row must succeed: %v", result)
	}
	got := client.Task.GetX(ctx, live.ID)
	if got.Status != entTask.StatusStopped {
		t.Errorf("running task status = %s, want stopped", got.Status)
	}
	if got.Error != "stopped by shepherd request" {
		t.Errorf("error = %q, want the StopTaskByID reason", got.Error)
	}
}

func TestApproveExecuteIssueEnqueuesWatchedWork(t *testing.T) {
	ctx := context.Background()
	client := withRequestTestEnv(t)
	app := requestsApp(t)

	workerSh := client.Sheep.Create().SetName("양순이").SetProvider(sheep.ProviderClaude).
		SetStatus(sheep.StatusIdle).SaveX(ctx)
	proj := client.Project.Create().SetName("bori").SetPath("/ws/bori").SetSheep(workerSh).SaveX(ctx)
	iss := client.Issue.Create().SetTitle("approved work").SetStatus("todo").
		SetProject(proj).SaveX(ctx)

	rec, err := manager.CreateShepherdRequest(manager.RequestExecuteIssue, "bori", iss.ID, "이 이슈를 실행해도 됩니다", 0)
	if err != nil {
		t.Fatal(err)
	}

	code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil)
	if code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, out)
	}
	row := out["data"].(map[string]any)["request"].(map[string]any)
	// The DB row keeps the language-neutral code; the response carries the ko
	// rendering of it (#665).
	stored, err := db.Client().ShepherdRequest.Query().
		Where(entreq.ID(rec.ID)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantStored := fmt.Sprintf("req:%s:%d: [", manager.RequestResultExecuteDone, iss.ID)
	if !strings.HasPrefix(stored.Result, wantStored) {
		t.Errorf("stored result = %q, want it to start with %q", stored.Result, wantStored)
	}
	if row["result"].(string) != manager.RenderRequestResult(stored.Result) {
		t.Errorf("response must render the stored code: response=%v stored=%q", row["result"], stored.Result)
	}
	if !strings.Contains(row["result"].(string), "실행 적재 완료") {
		t.Fatalf("execute result must be rendered in ko: %v", row["result"])
	}

	// The enqueued task exists AND the issue is watched (approved delegation =
	// watched work, #597): its completion wakes the shepherd review path.
	n, err := client.Task.Query().Where(entTask.HasIssueWith(entIssue.ID(iss.ID))).Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Error("no task was enqueued for the approved issue")
	}
	reloaded, err := client.Issue.Get(ctx, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.ShepherdWatch {
		t.Error("approved execute must mark the issue shepherd-watched")
	}
}

func TestApproveDeleteIssueRemovesIt(t *testing.T) {
	ctx := context.Background()
	client := withRequestTestEnv(t)
	app := requestsApp(t)

	proj := client.Project.Create().SetName("bori").SetPath("/ws/bori").SaveX(ctx)
	iss := client.Issue.Create().SetTitle("duplicate").SetStatus("todo").SetProject(proj).SaveX(ctx)

	rec, err := manager.CreateShepherdRequest(manager.RequestDeleteIssue, "bori", iss.ID, "중복 이슈", 0)
	if err != nil {
		t.Fatal(err)
	}

	code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil)
	if code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, out)
	}
	row := out["data"].(map[string]any)["request"].(map[string]any)
	if row["result"] != fmt.Sprintf(i18n.T().Requests.DeleteDoneFmt, iss.ID) {
		t.Fatalf("delete result: %v", row["result"])
	}
	stored, err := db.Client().ShepherdRequest.Query().Where(entreq.ID(rec.ID)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Result != fmt.Sprintf("req:%s:%d:", manager.RequestResultDeleteDone, iss.ID) {
		t.Errorf("stored delete result must stay a language-free code: %q", stored.Result)
	}

	if _, err := client.Issue.Get(ctx, iss.ID); err == nil {
		t.Error("the approved issue must be gone")
	}
}

func TestRejectRunsNoActionButWakes(t *testing.T) {
	ctx := context.Background()
	client := withRequestTestEnv(t)
	app := requestsApp(t)

	proj := client.Project.Create().SetName("bori").SetPath("/ws/bori").SaveX(ctx)
	iss := client.Issue.Create().SetTitle("keep me").SetStatus("todo").SetProject(proj).SaveX(ctx)

	rec, err := manager.CreateShepherdRequest(manager.RequestDeleteIssue, "bori", iss.ID, "지워도 될까요?", 0)
	if err != nil {
		t.Fatal(err)
	}

	code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/reject", map[string]any{"note": "삭제하지 마세요"})
	if code != http.StatusOK {
		t.Fatalf("reject: %d %v", code, out)
	}
	row := out["data"].(map[string]any)["request"].(map[string]any)
	if row["status"] != manager.RequestRejected || row["result"] != "삭제하지 마세요" {
		t.Errorf("rejection record = %v", row)
	}

	// NO action ran — the issue is still there.
	if _, err := client.Issue.Get(ctx, iss.ID); err != nil {
		t.Errorf("reject must not delete anything: %v", err)
	}

	// The shepherd still wakes (knowing "no" is what lets it change course).
	revs := shepherdReviewTasks(t)
	if len(revs) != 1 || !strings.Contains(revs[0].Prompt, "rejected") {
		t.Fatalf("rejection must wake the shepherd: %v", revs)
	}

	// Empty note stores the `rejected` code and renders the ko default.
	rec2, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "물음", 0)
	if err != nil {
		t.Fatal(err)
	}
	code, out = postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec2.ID)+"/reject", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("reject empty note: %d %v", code, out)
	}
	if out["data"].(map[string]any)["request"].(map[string]any)["result"] != "사용자가 거절했습니다." {
		t.Errorf("default rejection note missing: %v", out)
	}
}

// TestRequestResultsStoreNoDisplayLanguage pins #665 §2: nothing a handler
// later renders goes into the DB as prose. Approvals store `req:<code>` and
// rejections store either the `rejected` code or the user's verbatim note
// behind `note:`, so switching the display language re-renders old rows.
func TestRequestResultsStoreNoDisplayLanguage(t *testing.T) {
	ctx := context.Background()
	withRequestTestEnv(t)

	// approve: the `other` kind records a no-action result.
	other, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "확인", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ApproveShepherdRequest(other.ID); err != nil {
		t.Fatal(err)
	}

	// approve: a vanished stop target fails softly into the code.
	stop, err := manager.CreateShepherdRequest(manager.RequestStopTask, "", 999999, "멈춤", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ApproveShepherdRequest(stop.ID); err != nil {
		t.Fatal(err)
	}

	// reject: empty note → code, non-empty note → `note:` + verbatim text.
	emptyNote, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "물음", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.RejectShepherdRequest(emptyNote.ID, ""); err != nil {
		t.Fatal(err)
	}
	noted, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "물음", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.RejectShepherdRequest(noted.ID, "지금으로서는 어렵습니다"); err != nil {
		t.Fatal(err)
	}

	rows, err := db.Client().ShepherdRequest.Query().All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantStored := map[int]string{
		other.ID:     "req:" + manager.RequestResultOtherApproved + "::",
		stop.ID:      "", // error detail is provider text; only the prefix is pinned
		emptyNote.ID: "req:" + manager.RequestResultRejected + "::",
		noted.ID:     "note:지금으로서는 어렵습니다",
	}
	for _, r := range rows {
		stored, ok := wantStored[r.ID]
		if !ok {
			continue
		}
		if stored != "" && r.Result != stored {
			t.Errorf("request #%d stored %q, want %q", r.ID, r.Result, stored)
		}
		if !manager.HasRequestResultCode(r.Result) {
			t.Errorf("request #%d stored a display string: %q", r.ID, r.Result)
		}
	}

	// The ko rendering is produced at read time, not stored.
	rendered := manager.RenderRequestResult("req:" + manager.RequestResultOtherApproved + "::")
	if rendered != i18n.T().Requests.OtherApproved {
		t.Errorf("ko render = %q", rendered)
	}

	// A legacy row written before #665 keeps coming back verbatim.
	legacy := "승인 기록만 남겼습니다 (실행할 조치 없음)."
	if got := manager.RenderRequestResult(legacy); got != legacy {
		t.Errorf("legacy result must pass through, got %q", got)
	}

	// The same stored rows render in English after a language switch — the
	// whole point of storing codes instead of prose.
	i18n.Init("en")
	defer i18n.Init("ko")

	rows, err = db.Client().ShepherdRequest.Query().All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if strings.HasPrefix(r.Result, "note:") {
			continue // the user's own words are data, not a label
		}
		if got := manager.RenderRequestResult(r.Result); containsHangul(got) {
			t.Errorf("en render of stored %q is still Korean: %q", r.Result, got)
		}
	}
	if got := manager.RenderRequestResult("req:" + manager.RequestResultDeleteDone + ":42:"); got != "issue #42 deleted" {
		t.Errorf("en delete render = %q", got)
	}
	if got := manager.RenderRequestResult("note:지금으로서는 어렵습니다"); got != "지금으로서는 어렵습니다" {
		t.Errorf("the user's own note must never be translated: %q", got)
	}
}

func containsHangul(s string) bool {
	for _, r := range s {
		if r >= 0xAC00 && r <= 0xD7A3 {
			return true
		}
	}
	return false
}

// TestDecisionCoalescesIntoPendingReview pins #597's merge rule for request
// decisions: with a review task already pending, the decision is APPENDED to
// its prompt instead of stacking a second wake.
func TestDecisionCoalescesIntoPendingReview(t *testing.T) {
	withRequestTestEnv(t)
	app := requestsApp(t)

	pending, err := manager.EnqueueShepherdTask(manager.KindReview, "original review", 0)
	if err != nil {
		t.Fatal(err)
	}

	rec, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "coalesce me", 0)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := postJSON(t, app, "/api/shepherd/requests/"+strconv.Itoa(rec.ID)+"/approve", nil); code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, out)
	}

	revs := shepherdReviewTasks(t)
	if len(revs) != 1 {
		t.Fatalf("decision must merge into the pending review task, got %d tasks", len(revs))
	}
	if revs[0].ID != pending.ID {
		t.Errorf("the pre-existing pending review must be the one extended")
	}
	if !strings.Contains(revs[0].Prompt, "original review") || !strings.Contains(revs[0].Prompt, "[Shepherd request decision]") {
		t.Errorf("merged prompt missing either block:\n%s", revs[0].Prompt)
	}
}

// ---- requester identity -----------------------------------------------------

func TestRequestListShowsRequester(t *testing.T) {
	ctx := context.Background()
	client := withRequestTestEnv(t)
	app := requestsApp(t)

	mgrSheep := client.Sheep.Create().SetName(names.ManagerName).SetStatus(sheep.StatusIdle).SaveX(ctx)
	caller := client.Task.Create().SetPrompt("shepherd run").SetStatus(entTask.StatusRunning).
		SetSheepID(mgrSheep.ID).SaveX(ctx)

	if _, err := manager.CreateShepherdRequest(manager.RequestOther, "", 0, "목자의 요청", caller.ID); err != nil {
		t.Fatal(err)
	}

	code, out := getJSON(t, app, "/api/shepherd/requests")
	if code != http.StatusOK {
		t.Fatalf("list: %d %v", code, out)
	}
	row := out["data"].(map[string]any)["requests"].([]any)[0].(map[string]any)
	if row["requester_sheep"] != names.ManagerName {
		t.Errorf("requester_sheep = %v, want %s", row["requester_sheep"], names.ManagerName)
	}
	if int(row["requested_by_task_id"].(float64)) != caller.ID {
		t.Errorf("requested_by_task_id = %v, want %d", row["requested_by_task_id"], caller.ID)
	}
}

// ---- autonomy settings + status card ----------------------------------------

func TestShepherdConfigAutonomyFields(t *testing.T) {
	withShepherdTestEnv(t)
	app := shepherdApp(t)

	// Defaults: execute / 3 / 0 (no limit) — effective values, not raw keys.
	code, payload := getShepherdConfig(t, app)
	if code != http.StatusOK {
		t.Fatalf("GET config: %d %v", code, payload)
	}
	data := payload["data"].(map[string]any)
	if data["autonomy"] != "execute" {
		t.Errorf("default autonomy = %v, want execute", data["autonomy"])
	}
	if data["max_active_delegations"] != 3.0 {
		t.Errorf("default max_active_delegations = %v, want 3", data["max_active_delegations"])
	}
	if data["daily_cost_limit_usd"] != 0.0 {
		t.Errorf("default daily_cost_limit_usd = %v, want 0", data["daily_cost_limit_usd"])
	}

	for _, tier := range []string{"report", "plan", "execute", "full"} {
		code, payload = patchShepherdConfig(t, app, map[string]any{"autonomy": tier})
		if code != http.StatusOK {
			t.Fatalf("PATCH autonomy=%s: %d %v", tier, code, payload)
		}
		if got := payload["data"].(map[string]any)["autonomy"]; got != tier {
			t.Errorf("stored autonomy = %v, want %s", got, tier)
		}
	}

	// Unknown tiers are rejected (AutonomyTier would silently re-map them).
	code, payload = patchShepherdConfig(t, app, map[string]any{"autonomy": "yolo"})
	if code != http.StatusBadRequest {
		t.Fatalf("bad tier: %d %v", code, payload)
	}

	// Caps: 0 is legal (default / no limit), negatives are rejected.
	code, payload = patchShepherdConfig(t, app, map[string]any{
		"max_active_delegations": 5, "daily_cost_limit_usd": 12.5,
	})
	if code != http.StatusOK {
		t.Fatalf("caps: %d %v", code, payload)
	}
	data = payload["data"].(map[string]any)
	if data["max_active_delegations"] != 5.0 || data["daily_cost_limit_usd"] != 12.5 {
		t.Errorf("caps round-trip failed: %v", data)
	}
	if code, payload = patchShepherdConfig(t, app, map[string]any{"max_active_delegations": -1}); code != http.StatusBadRequest {
		t.Fatalf("negative delegations: %d %v", code, payload)
	}
	if code, payload = patchShepherdConfig(t, app, map[string]any{"daily_cost_limit_usd": -0.5}); code != http.StatusBadRequest {
		t.Fatalf("negative cost limit: %d %v", code, payload)
	}

	// 0 on delegations falls back to the effective default 3 in the payload.
	if code, payload = patchShepherdConfig(t, app, map[string]any{"max_active_delegations": 0}); code != http.StatusOK {
		t.Fatalf("zero delegations: %d %v", code, payload)
	}
	if got := payload["data"].(map[string]any)["max_active_delegations"]; got != 3.0 {
		t.Errorf("0 stored must report the effective default 3, got %v", got)
	}
}

func TestShepherdStatusAutonomyCard(t *testing.T) {
	ctx := context.Background()
	client := withShepherdTestEnvForStatus(t)
	app := shepherdApp(t)

	viper.Set("shepherd_autonomy", "plan")
	viper.Set("shepherd_daily_cost_limit_usd", 5.0)

	// One active delegation on a watched issue + today's spend over the cap.
	proj := client.Project.Create().SetName("bori").SetPath("/ws/bori").SaveX(ctx)
	watched := client.Issue.Create().SetTitle("w").SetStatus("todo").
		SetShepherdWatch(true).SetProject(proj).SaveX(ctx)
	client.Task.Create().SetPrompt("delegated").SetStatus(entTask.StatusPending).
		SetIssueID(watched.ID).SetProject(proj).SaveX(ctx)
	client.Task.Create().SetPrompt("spent").SetStatus(entTask.StatusCompleted).
		SetShepherdKind(manager.KindReview).SetCostUsd(6.0).SaveX(ctx)

	data := shepherdStatus(t, app)
	if data["autonomy_tier"] != "plan" {
		t.Errorf("autonomy_tier = %v, want plan", data["autonomy_tier"])
	}
	if data["max_active_delegations"] != 3.0 || data["active_delegations"] != 1.0 {
		t.Errorf("delegations = %v/%v, want max 3 active 1", data["max_active_delegations"], data["active_delegations"])
	}
	if data["daily_cost_limit_usd"] != 5.0 {
		t.Errorf("daily_cost_limit_usd = %v, want 5", data["daily_cost_limit_usd"])
	}
	spent, _ := data["today_cost"].(float64)
	if spent < 5.99 {
		t.Errorf("today_cost (combined window) = %v, want ≥ 6", spent)
	}
	if data["cost_limit_exceeded"] != true {
		t.Errorf("over the cap must flip cost_limit_exceeded: %v", data["cost_limit_exceeded"])
	}

	// Under the cap → exceeded false.
	viper.Set("shepherd_daily_cost_limit_usd", 100.0)
	data = shepherdStatus(t, app)
	if data["cost_limit_exceeded"] != false {
		t.Errorf("under the cap: %v", data["cost_limit_exceeded"])
	}
}

// withShepherdTestEnvForStatus is withShepherdTestEnv but returns the client
// and shares one in-memory DB (the default fixture works for status reads).
func withShepherdTestEnvForStatus(t *testing.T) *ent.Client {
	t.Helper()
	withShepherdTestEnv(t)
	return db.Client()
}

func shepherdStatus(t *testing.T, app *fiber.App) map[string]any {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/shepherd/status", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	body := mustRead(resp)
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return out["data"].(map[string]any)
}
