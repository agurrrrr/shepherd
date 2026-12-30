package embedded

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/internal/config"
)

// DefaultTemperature is the default sampling temperature for the embedded agent.
const DefaultTemperature = 0.7

// DefaultFrequencyPenalty / DefaultPresencePenalty discourage local models from
// looping on the same token/phrase (task #6008). Values kept modest so creative
// tasks aren't overly constrained.
const DefaultFrequencyPenalty = 0.3
const DefaultPresencePenalty = 0.3

// ResolveFrequencyPenalty returns the configured frequency penalty, or the
// default when the endpoint has no explicit setting.
func ResolveFrequencyPenalty(p *float32) float32 {
	if p == nil {
		return DefaultFrequencyPenalty
	}
	return *p
}

// ResolvePresencePenalty returns the configured presence penalty, or the
// default when the endpoint has no explicit setting.
func ResolvePresencePenalty(p *float32) float32 {
	if p == nil {
		return DefaultPresencePenalty
	}
	return *p
}

// imagePathRe matches image file paths in text (used by extractAttachedImages
// and MarkPreReadImages). Kept at package level to avoid recompiling the same
// regex in two places.
var imagePathRe = regexp.MustCompile(`(/[^\s"\']+?\.(jpg|jpeg|png|gif|webp|bmp|JPG|JPEG|PNG|GIF|WEBP|BMP))`)

// maxRepeatedToolTurns is the number of consecutive turns with an identical
// tool-call signature tolerated before the task is declared stuck. Five
// identical calls in a row (e.g. read_file on an image the model cannot view)
// is never legitimate progress.
const maxRepeatedToolTurns = 4

// maxFutureIntentionNudges bounds how many times the future-intention guard
// (task #6290, mitigation ①) will nudge a model that keeps *declaring* work
// ("이제 ~하겠습니다") without actually doing it. Once exceeded, the task is
// marked incomplete instead of being nudged forever — this stops the
// token-burning loop a confused model can fall into (task #6294). State-changing
// tool calls (bash/write_file/edit_file) reset the counter, so a model that
// declares then actually acts never exhausts the budget.
//
// Task #7751 refined the guard: it only arms when state-changing tools are
// available, only fires when none have been used yet (incomplete evidence), and
// the nudge text offers an escape hatch for analysis/advisory completions.
const maxFutureIntentionNudges = 2

// futureIntentionNudgeBody is the plain body of the future-intention turn-end
// nudge (wrapped by systemReminder). Escape hatch included so a strong model
// that already finished (or is only advising) can restate and complete rather
// than being forced into a no-op tool call. Tool names are intentionally
// omitted — naming bash/write_file biased models toward unnecessary writes
// (task #7751 (B)).
//
// Task #8004: the escape hatch now names an explicit phrase the model can
// copy ("이 답변은 분석·권고이며 추가 실행이 필요 없습니다") — task #8003
// showed the abstract "그렇게 명시하고" wording left the model unable to find
// the exit, so it repeated the same future-form ending until forced
// incomplete. The phrase is detected by claimsAdvisoryCompletion.
const futureIntentionNudgeBody = "위에서 선언한 작업이 아직 남아 있다면 지금 실행해주세요. " +
	"이 답변이 도구 실행이 아닌 조언·안내·분석·권고라면, '이 답변은 분석·권고이며 추가 실행이 필요 없습니다'라고 " +
	"명시한 뒤 최종 답변을 다시 작성해주세요. 도구 호출이 필요한 작업이라면 지금 바로 호출해주세요."

// maxPauseSummaryNudges bounds how many times the pause-summary guard (task
// #6690) nudges a model that voluntarily writes a "paused, continue later"
// handoff-style summary ("진행 상황 요약 (중단 시점)", "다음 라운드에서 계속")
// instead of finishing. Once exceeded, the remaining work is routed through the
// real context handoff (queued as a follow-up) so it isn't silently abandoned;
// if no handoff is available the task is reported incomplete rather than being
// falsely marked complete.
const maxPauseSummaryNudges = 2

// maxThinkingTruncNudges bounds how many times a turn that spent the whole
// max_tokens on reasoning (finish_reason "length", no content, no tool call)
// is nudged to act instead of being handed off (issue #347). Such a turn is an
// output-cap problem, not a context overflow: a handoff makes the follow-up
// re-read the same files, rebuild the same prompt and stall at the same point
// (tasks #10010→#10023). Past the bound the old handoff/incomplete path runs.
// A turn that executes tool calls resets the counter.
const maxThinkingTruncNudges = 2

// thinkingTruncatedNudgeBody is the plain body of the thinking-truncation
// nudge (wrapped by systemReminder). The truncated reasoning is not kept in
// history (it may be loop output), so the model is told it is gone and asked
// for one concrete step instead of re-planning the whole change.
const thinkingTruncatedNudgeBody = "직전 응답은 추론(thinking)만 하다가 출력 한도(max_tokens)에 도달해 잘렸고, " +
	"그 추론 내용은 대화에 남지 않았습니다. 전체 계획을 다시 길게 세우지 말고, " +
	"지금 바로 첫 번째 단계의 도구 호출 하나(파일 수정 또는 명령 실행)를 실행하세요. " +
	"큰 파일은 한 번에 write_file로 쓰지 말고 edit_file로 나눠서 수정하세요."

// injectedReplyNudgeBody is the plain body of the injected-message reply
// nudge (wrapped by systemReminder). After a mid-run injected user message,
// the model can answer that message with text only ("확인했습니다. 이제 구현을
// 계속하겠습니다.") and the loop would take the tool-less turn as the final
// answer, ending the task mid-work (task #10095). The future-intention guard
// misses this once any tool has run, and present-tense endings ("추가합니다")
// slip past its regex, so the first text-only turn after an injection gets
// this one-shot reminder instead. The body leaves room for an injection that
// asked to stop or changed the task, and for a task that is really done.
const injectedReplyNudgeBody = "작업 도중 사용자 메시지가 들어온 뒤 도구 호출 없이 텍스트 답변만 나왔습니다. " +
	"그 답변이 사용자 메시지에 대한 응답이었고 원래 작업이 아직 끝나지 않았다면, 지금 바로 다음 단계의 도구 호출로 원래 작업을 이어 가세요. " +
	"사용자 메시지가 작업 중단이나 변경을 요청했다면 그 요청을 따르세요. " +
	"원래 작업이 실제로 모두 끝났다면 무엇을 완료했는지 최종 보고를 작성하세요."

// maxTokensCap bounds max_tokens for every request (task #6955, §4.3) to limit
// the damage when the repetition guard is slow to catch a loop. With 92K
// context, the old ContextTokens/4 = 23K let a looping model burn 17 minutes
// (task #6944). 12288 tokens (~20K chars of payload) can still cut a large
// write_file mid-content (task #7412); dispatchTool refuses repaired
// file-mutating args so a silent prefix is never persisted.
const maxTokensCap = 12288

// requestMaxTokens is the max_tokens sent with agent-loop and handoff
// requests: a quarter of the context window, capped at maxTokensCap.
func requestMaxTokens(contextTokens int) int {
	maxTok := contextTokens / 4
	if maxTok > maxTokensCap {
		maxTok = maxTokensCap
	}
	return maxTok
}

// requestReasoningBudget is the reasoning_budget_tokens sent with a request
// whose max_tokens is maxTok: the configured budget, clamped to maxTok/2 so at
// least half of the output cap stays for the answer and tool-call arguments.
// Returns 0 (field omitted) when no budget is configured.
func requestReasoningBudget(configured, maxTok int) int {
	if configured <= 0 {
		return 0
	}
	if half := maxTok / 2; configured > half {
		return half
	}
	return configured
}

// Todo gate max fires is defined in todo.go as maxTodoGateNudges (=2), matching
// grok DEFAULT_TODO_GATE_MAX_FIRES. Opt-in via ExecuteOptions.TodoGateEnabled.

// emptyResponseNudgeBody is the plain body of the empty-response continue
// nudge. Injected as role:user wrapped in systemReminder so the model can
// distinguish it from real user speech (Phase 2-2 / task #7547).
const emptyResponseNudgeBody = "Please continue with the task."

// systemReminder wraps automatic system guidance so the model can distinguish
// it from real user speech. Trigger logic and fire bounds are unchanged —
// only the envelope. Convention is documented in the embedded system prompt.
func systemReminder(body string) string {
	return "<system-reminder>\n" + body + "\n</system-reminder>"
}

// replacementCharRatio / minDegenerateRunes gate the degeneration guard. A
// short reply with a stray U+FFFD must not trip it, so require both a minimum
// length and a high replacement-char fraction.
const replacementCharRatio = 0.2
const minDegenerateRunes = 20

// toolCallsSignature builds a stable, order-independent signature for a turn's
// tool calls (name + trimmed args). Used to detect a model stuck repeating the
// exact same call(s) turn after turn. Returns "" for no calls.
func toolCallsSignature(calls []ToolCall) string {
	return toolCallsSignatureWithRegistry(calls, nil)
}

// toolCallsSignatureWithRegistry is toolCallsSignature with awareness of
// read_file paging progress. Consecutive read_file calls that omit the offset
// auto-advance through the file (see ToolRegistry.readfile), so their args stay
// byte-identical even though each returns a different page. Folding the last
// read position into the signature keeps that legitimate progress from tripping
// the stuck guard, while a model that keeps re-reading the SAME exhausted file
// still produces a stable signature and is caught (task #6505).
func toolCallsSignatureWithRegistry(calls []ToolCall, tr *ToolRegistry) string {
	if len(calls) == 0 {
		return ""
	}
	parts := make([]string, 0, len(calls))
	for _, tc := range calls {
		sig := tc.Func.Name + "(" + strings.TrimSpace(tc.Func.Args) + ")"
		if tr != nil && tc.Func.Name == "read_file" && tr.lastReadEndLine > 0 {
			if p, ok := readFilePath(tc); ok {
				if resolved, err := tr.safePath(p); err == nil && resolved == tr.lastReadPath {
					sig += fmt.Sprintf("@%d", tr.lastReadEndLine)
				}
			}
		}
		parts = append(parts, sig)
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

// readFilePath extracts the "path" argument from a read_file tool call,
// reporting false when the args are unparseable or carry no usable path.
func readFilePath(tc ToolCall) (string, bool) {
	args, err := normalizeJSON(tc.Func.Args)
	if err != nil {
		return "", false
	}
	p, ok := args["path"].(string)
	return p, ok && p != ""
}

// isDegenerateOutput reports whether s is dominated by U+FFFD replacement
// characters — the hallmark of a local model producing broken multi-byte text
// after a silent context shift (task #6145). Short strings are exempt so a
// single stray replacement character does not trip the guard.
func isDegenerateOutput(s string) bool {
	total, bad := 0, 0
	for _, r := range s {
		total++
		if r == '�' {
			bad++
		}
	}
	if total < minDegenerateRunes {
		return false
	}
	return float64(bad)/float64(total) >= replacementCharRatio
}

// isFutureIntention reports whether the text ends with a future-action intention
// declaration like "다시 빌드해보겠습니다", "let me now build", "I'll now run" —
// patterns where the model announces what it *will* do but doesn't actually call
// a tool. This is a key symptom of false-completion (task #6290, mitigation ①).
//
// futureIntentionKorean is ANCHORED to the end of the (punctuation-stripped)
// text and gated on an action-verb stem followed by a volitional ending
// (~겠습니다 / ~할게요 / ~하려고 합니다 / ~할 예정). It deliberately does NOT
// require a leading adverb (이제/지금부터) — that requirement is exactly why the
// original regex missed "다시 빌드해보겠습니다" (task #6294). Past-tense endings
// (했습니다/완료했습니다) are not matched: those report finished work, so they
// are genuine completions and must not be treated as stalls.
var futureIntentionKorean = regexp.MustCompile(
	`(하|해|보|봐|드리|만들|적용|진행|시작|실행|수정|확인|작성|추가|빌드|컴파일|테스트|점검|살펴|이어|계속|완성|정리|구현|생성|변경|시도)(아야|어야|야)?(겠습니다|겠어요|겠네요|겠음)$` +
		`|(할게요|할께요|해볼게요|볼게요|해드릴게요|을게요|를게요)$` +
		`|(려고\s*합니다|려\s*합니다|할\s*예정입니다|할\s*것입니다|할\s*계획입니다)$`)

// futureIntentionEnglish matches first-person future declarations. Scoped to the
// last 1–2 sentences by isFutureIntention (task #7751 (D)) so a polished final
// report that mentions a follow-up mid-text ("Next, I'll…") no longer fires.
// A first-person subject is required so "you can run …" suggestions don't trip it.
var futureIntentionEnglish = regexp.MustCompile(`(?i)\b(let me (now |then |go ahead and |try to )?(finish|complete|implement|build|rebuild|run|re-?run|execute|check|verify|test|fix|continue|add|create|update|write)|i('ll| will|'m going to| am going to)( now| then| also| next)? (finish|complete|implement|build|rebuild|run|re-?run|execute|check|verify|test|fix|continue|add|create|update|write)|now i('ll| will)|next,? i('ll| will))\b`)

// futureIntentionTrailing is the set of trailing characters stripped before the
// end-anchored Korean check, so a trailing ". ! ~ … 。" or quote doesn't defeat $.
const futureIntentionTrailing = " \t\r\n.!?~…。\"'’”)】」』"

// lastSentences returns the trailing n sentence-like clauses of s. Used to
// scope English future-intention matching to the end of the message (Korean
// already end-anchors via $). n<=0 or empty input returns s unchanged.
func lastSentences(s string, n int) string {
	s = strings.TrimSpace(s)
	if s == "" || n <= 0 {
		return s
	}
	// Collect byte offsets where a new sentence likely begins (after .!? or
	// newline followed by whitespace / end).
	starts := []int{0}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '.' && c != '!' && c != '?' && c != '\n' {
			continue
		}
		j := i + 1
		for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
			j++
		}
		if j < len(s) && j > starts[len(starts)-1] {
			starts = append(starts, j)
		}
	}
	if len(starts) <= n {
		return s
	}
	return s[starts[len(starts)-n]:]
}

// hasStateChangingTools reports whether the active tool set includes at least
// one tool that can satisfy/reset the future-intention guard. Read-only
// executions (analysis, review, advisory, disallowed Write/Bash skills) must
// not arm the guard — reset is structurally impossible there (task #7751 (A)).
func hasStateChangingTools(toolDefs []OpenAIToolDef) bool {
	for _, t := range toolDefs {
		name := t.Function.Name
		if IsShellTool(name) || name == "write_file" || name == "edit_file" {
			return true
		}
	}
	return false
}

// thinkTagBlockRe matches a closed <think> / <thinking> wrapper some reasoning
// models (Qwen3, DeepSeek-R1 style) leave inside content instead of (or as
// well as) reasoning_content. Unclosed leftovers are stripped by thinkTagOpenRe.
var thinkTagBlockRe = regexp.MustCompile(`(?is)<think(?:ing)?\b[^>]*>.*?</think(?:ing)?>`)
var thinkTagOpenRe = regexp.MustCompile(`(?is)<think(?:ing)?\b[^>]*>.*`)

// stripThinkingBlocks removes thinking markup from a model message so turn-end
// guards judge the user-visible answer only. Reasoning models often plan in
// future tense ("먼저 history를 조회하겠습니다") inside a thought; that is not
// a false-completion declaration.
func stripThinkingBlocks(s string) string {
	s = thinkTagBlockRe.ReplaceAllString(s, "")
	s = thinkTagOpenRe.ReplaceAllString(s, "")
	if !strings.Contains(s, "💭") {
		return strings.TrimSpace(s)
	}
	var kept []string
	inThought := false
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "💭") {
			inThought = true
			continue
		}
		if inThought && (strings.HasPrefix(line, "   ") || strings.TrimSpace(line) == "") {
			continue
		}
		inThought = false
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func compactSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// minReasoningEchoRunes is the shortest content that may be treated as a
// thought-echo. Below this, a stray shared token must not hide a real answer.
const minReasoningEchoRunes = 8

// isReasoningEcho reports whether content is just the thought (or a slice of
// it) copied into the answer field. Grok / Qwen thinking models often do this:
// the live UI shows only the 💭 card, but msg.Content still carries the same
// plan sentence and used to trip the future-intention guard.
func isReasoningEcho(content, reasoning string) bool {
	c := compactSpace(content)
	r := compactSpace(reasoning)
	if c == "" || r == "" {
		return false
	}
	if c == r {
		return true
	}
	if len([]rune(c)) < minReasoningEchoRunes {
		return false
	}
	return strings.Contains(r, c)
}

// visibleAnswer is the user-facing completion text used by turn-end guards.
// Thinking markup and reasoning-content echoes are treated as empty so a
// thought-only turn is not judged as a finished (or false-finished) answer.
func visibleAnswer(content, reasoning string) string {
	s := stripThinkingBlocks(content)
	if s == "" {
		return ""
	}
	if isReasoningEcho(s, reasoning) {
		return ""
	}
	return s
}

func isFutureIntention(content string) bool {
	s := strings.TrimSpace(stripThinkingBlocks(content))
	if s == "" {
		return false
	}
	// English: only the last two sentences (task #7751 (D)). Full-text
	// contains-match was the main false-positive source for well-written reports.
	if futureIntentionEnglish.MatchString(lastSentences(s, 2)) {
		return true
	}
	// Korean: only the final clause matters — strip trailing punctuation/quotes
	// and look for a volitional ending at the very end of the message.
	if futureIntentionKorean.MatchString(strings.TrimRight(s, futureIntentionTrailing)) {
		return true
	}
	return false
}

// advisoryQuestionSignals match prompts that read as pure advisory/how-to
// questions (task #8004, P0-1). Such prompts need no bash/write_file execution
// to answer, so the future-intention guard must not demand one.
var advisoryQuestionSignals = regexp.MustCompile(
	`\?|？|없을까|없나요|있을까|있나요|방법|어떻게|어찌|왜|무엇|뭔가요|뭔지|알려|how to|how do|how can|is there a way|what is|what's|why does|why is`)

// advisoryActionSignals match prompts that contain a strong execution
// directive. Their presence overrides advisoryQuestionSignals — "어떻게 고쳐?"
// is a question but clearly demands a code change, so the guard stays armed.
var advisoryActionSignals = regexp.MustCompile(
	`(?i)고쳐|수정해|구현해|적용해|실행해|설치해|배포해|커밋해|푸시해|머지해|작성해|만들어|추가해|삭제해|변경해|반영해|재시작해|기록해|정리해|빌드해|테스트해|fix|implement|apply|deploy|commit|push|merge|create|delete|update|modify|refactor|install|run the|build the|write the`)

// isAdvisoryPrompt reports whether the user prompt reads as a pure
// advisory/Q&A request (task #8004, P0-1). Heuristic: contains a question
// signal AND no strong execution directive. When true, the future-intention
// guard does not arm UNLESS the model itself starts using state-changing
// tools (bash/write_file) — once it does, the work has become an execution
// and the strict guard applies (prevents #6294 regression through the
// advisory loophole).
func isAdvisoryPrompt(prompt string) bool {
	s := strings.TrimSpace(prompt)
	if s == "" {
		return false
	}
	if advisoryActionSignals.MatchString(s) {
		return false
	}
	return advisoryQuestionSignals.MatchString(s)
}

// advisoryCompletionSignals match an explicit statement that the answer is
// advisory/analysis and no further execution is needed (task #8004, P0-2).
// The nudge body tells the model to use exactly this phrasing.
var advisoryCompletionSignals = regexp.MustCompile(
	`추가\s*실행이\s*필요\s*없|실행이\s*아닌\s*(안내|분석|권고|조언)|(분석|권고|조언|안내)(이|입니다|이며)|분석·권고|advisory (answer|only)|no (further )?(execution|tool calls?) (is )?(needed|required)`)

// minAdvisoryCompletionRunes is the minimum body length for the advisory
// escape hatch. A bare "분석입니다" one-liner must not bypass the guard — the
// model must have actually produced the substantive answer it was nudged for.
const minAdvisoryCompletionRunes = 200

// claimsAdvisoryCompletion reports whether the message explicitly declares
// itself an advisory/analysis answer with a substantive body (task #8004,
// P0-2). This is the codified escape hatch: the future-intention nudge tells
// the model to state this, and when it does (with a real answer attached) the
// loop accepts the completion even if the closing sentence uses volitional
// endings — advisory answers naturally end with "해 보세요/드리겠습니다".
func claimsAdvisoryCompletion(content string) bool {
	s := strings.TrimSpace(content)
	if len([]rune(s)) < minAdvisoryCompletionRunes {
		return false
	}
	return advisoryCompletionSignals.MatchString(s)
}

// advisoryCompletedAtTurnN reports whether the advisory escape hatch applies
// (task #8004, P0-2): the message explicitly declares itself an advisory
// answer with a substantive body, AND at least one nudge already fired. The
// nudge-first requirement exists because the model only learns the exact
// phrase from the nudge body — a first-turn future intention without it still
// gets nudged, keeping the #6294 defense intact.
func advisoryCompletedAtTurnN(nudges int, content string) bool {
	return nudges > 0 && claimsAdvisoryCompletion(content)
}

// futureIntentionGuardArmed is the pure decision behind mitigation ①'s fire
// condition, extracted for table-driven testing (task #8004, P2-7).
func futureIntentionGuardArmed(writeToolsAllowed, advisoryPrompt, bashCalled, codeModified, anyToolCalled bool, nudges int, content string) bool {
	return writeToolsAllowed &&
		!advisoryPrompt &&
		!advisoryCompletedAtTurnN(nudges, content) &&
		!bashCalled && !codeModified && !anyToolCalled &&
		isFutureIntention(content)
}

// pauseSummaryPattern matches the high-signal cues of a "paused mid-work,
// continue later" handoff-style summary. Deliberately narrow: it only matches
// phrasing that explicitly frames the message as an interruption point, never
// the generic "remaining/optional follow-up" wording that legitimately closes a
// completed task ("남은 개선 사항으로는…", "further work could…"). Case-insensitive
// (harmless for Korean, which is caseless).
var pauseSummaryPattern = regexp.MustCompile(
	`(?i)중단\s*시점|중단된\s*시점|작업이\s*중단|여기서\s*중단|다음\s*라운드|다음\s*세션|다음\s*작업에서\s*계속|다음에\s*이어|다음에\s*계속|이어서\s*진행하겠|to be continued|next (round|session)|pick up where|continue (in|with|on) the next`)

// isPauseSummary reports whether the model's final text answer reads as a
// "paused, will continue later" handoff summary rather than a genuine
// completion. A long continuation task — primed by the previous tasks' handoff
// summaries sitting in its context — sometimes voluntarily writes a progress
// summary and stops calling tools. The loop would otherwise treat that
// no-tool-call turn as a successful completion and mark the task done with the
// work abandoned and nothing queued to resume it (task #6690). This guard lets
// the loop catch that case and either nudge the model to keep going or route the
// remainder through the real context handoff.
func isPauseSummary(content string) bool {
	s := strings.TrimSpace(content)
	if s == "" {
		return false
	}
	return pauseSummaryPattern.MatchString(s)
}

// Run executes the embedded agent loop: model → tool calls → execute → retry.
func Run(ctx context.Context, opts ExecuteOptions) (*ExecuteResult, error) {
	if opts.MaxIterations <= 0 {
		opts.MaxIterations = DefaultMaxIterations
	}
	if opts.ContextTokens <= 0 {
		opts.ContextTokens = DefaultContextTokens
	}

	// Build initial messages
	messages := []ChatMessage{
		{Role: ChatRoleSystem, Content: opts.SystemPrompt},
	}

	// If the user prompt has "[Attached files]", extract image paths and load
	// them as actual image_url content parts so the vision model can see them.
	// Without this, the model only sees file paths as text and cannot analyze
	// the image content, leading to incorrect responses.
	userMsg := ChatMessage{Role: ChatRoleUser}
	if strings.Contains(opts.UserPrompt, "[Attached files]") {
		parts := extractAttachedImages(opts.UserPrompt)
		if len(parts) > 0 {
			userMsg.ContentParts = parts
			// Strip the [Attached files] block from the text content so the
			// model doesn't see redundant file paths alongside the actual images.
			userMsg.Content = stripAttachedFilesBlock(opts.UserPrompt)
		} else {
			// No valid images found; fall back to plain text.
			userMsg.Content = opts.UserPrompt
		}
	} else {
		userMsg.Content = opts.UserPrompt
	}
	messages = append(messages, userMsg)

	// The configured URL is used as-is; NewClient only expands legacy
	// OpenAI-base shapes (see ResolveChatURL).
	client := NewClientWithAuth(opts.BaseURL, opts.APIKey, opts.Model, opts.Auth, opts.GitHubToken)
	// Set endpoint concurrency limiter (#7461: LLM call-level gating).
	// nil = unlimited (max_concurrent=0). The semaphore is acquired in
	// AccumulateStreamWithProgress before each streaming LLM call and released
	// after, so a parent waiting for spawn_subagents results automatically
	// frees its slot.
	client.SetSemaphore(opts.Semaphore)
	toolRegistry := NewToolRegistry(opts.ProjectPath, opts.SheepName, opts.MCPDefs, opts.MCPDispatch)
	toolRegistry.SetTaskEnv(opts.TaskEnv)

	// Wire the subagent spawner into the internal ToolRegistry. Without this,
	// the tool definition (from opts.Tools) is visible to the model but
	// HasSubagentSpawner() returns false, so the loop's dispatch bypass at
	// line 605 is skipped and the call falls through to dispatchTool which
	// returns "unknown tool: spawn_subagents".
	if opts.SubagentSpawner != nil {
		toolRegistry.SetSubagentSpawner(opts.SubagentSpawner)
	}

	// Opt-in todo_write + turn-end incomplete gate (Phase 3-2). Default off.
	// Server also EnableTodo on its registry so opts.Tools includes the def;
	// this enables Dispatch and session TodoState on the loop-owned registry.
	if opts.TodoGateEnabled {
		toolRegistry.EnableTodo()
	}

	// Vision is enabled either by the endpoint's model capability (opts.Vision)
	// or because the task prompt carries attached files (the web UI prepends an
	// "[Attached files]" block). The capability flag is the important case: a
	// vision model running a task with no attachments (e.g. "capture a screenshot
	// and check the screen") must still be able to view images it produces at
	// runtime via read_file. The marker is kept as an OR so existing
	// attachment-based tasks on non-vision-flagged endpoints keep working (task
	// #6145: a vision model was blinded because only the marker gated vision).
	hasAttachedFiles := strings.Contains(opts.UserPrompt, "[Attached files]")
	toolRegistry.SetVision(opts.Vision || hasAttachedFiles)

	// Pre-register any image paths mentioned in the initial prompt as already
	// read. This prevents the model from calling read_file on them — they are
	// already provided in the context. Without this, the model may enter an
	// infinite loop of calling read_file → image loaded → call read_file again.
	if hasAttachedFiles {
		toolRegistry.MarkPreReadImages(opts.UserPrompt)
	}

	// Override tool definitions if provided
	var toolDefs []OpenAIToolDef
	if len(opts.Tools) > 0 {
		toolDefs = opts.Tools
	} else {
		toolDefs = toolRegistry.OpenAIToolDefs()
	}
	// Future-intention guard only arms when a reset path exists (task #7751 (A)).
	writeToolsAllowed := hasStateChangingTools(toolDefs)
	// Prompt-size estimate for trimming/handoff: counts toolDefs and is
	// calibrated by each response's usage.prompt_tokens (issue #348).
	promptEst := newPromptEstimator(toolDefs)

	var (
		totalPromptTokens     int64
		totalCompletionTokens int64
		// totalCostUSD accumulates cost from sub-agent executions. Local LLM
		// endpoints report 0 cost, so this only matters when sub-agents use a
		// paid API endpoint (#7461 I3).
		totalCostUSD     float64
		consecutiveEmpty int
		// Stuck-guard state: a confused local model (e.g. one blinded to an
		// image it keeps trying to read) can repeat the exact same tool call
		// turn after turn, making no progress while the context grows until it
		// degenerates (task #6145). lastToolSig holds the previous turn's tool
		// signature; repeatedToolTurns counts consecutive identical repeats.
		lastToolSig       string
		repeatedToolTurns int
		// False-completion guard state (task #6290): bashCalled tracks whether bash
		// ran; codeModified tracks whether write_file/edit_file ran, so the
		// future-intention guard can tell execution from declaration-only turns;
		// futureIntentionNudges counts consecutive future-intention stalls so the
		// nudge loop is bounded (task #6294).
		bashCalled            bool
		codeModified          bool
		futureIntentionNudges int
		// anyToolCalled tracks whether ANY tool ran this session (task #8004,
		// P1-4). A model that gathered information via read/get_history and then
		// answered is making progress even without state-changing calls — the
		// future-intention guard must not treat it as "did nothing". It is a
		// gate CONDITION only: it deliberately does NOT reset the nudge counter
		// (read-then-redeclare ping-pong must still hit the cap; the stuck
		// guard #6145 and total turn bound defend separately).
		anyToolCalled bool
		// advisoryPrompt records whether the user prompt reads as a pure
		// advisory/Q&A request (task #8004, P0-1). When true the future-
		// intention guard does not arm — unless the model itself starts using
		// state-changing tools, which upgrades the session to strict mode.
		advisoryPrompt bool
		// pauseSummaryNudges counts consecutive "paused, continue later" handoff
		// summaries so that guard's nudge loop is bounded (task #6690).
		pauseSummaryNudges int
		// todoGateNudges bounds the opt-in incomplete-todo turn-end gate
		// (Phase 3-2). Only active when opts.TodoGateEnabled; does not replace
		// the regex guards above — they still run first.
		todoGateNudges int
		// thinkingTruncNudges counts reasoning-only turns cut at max_tokens
		// that were nudged instead of handed off (issue #347). Reset by any
		// turn that executes tool calls.
		thinkingTruncNudges int
		// injectReplyPending is set when a user message is injected mid-run
		// and cleared by the first text-only turn after it, which is nudged
		// once to resume the original task instead of completing (task
		// #10095). Tool-call turns leave it set: the model may acknowledge the
		// injection, keep working, and only stall several turns later.
		injectReplyPending bool
	)

	// Task #8004 (P0-1): advisory/Q&A prompts need no execution to answer, so
	// the future-intention guard starts disarmed for them. It re-arms the
	// moment the model uses a state-changing tool (see markToolUsed), because
	// from that point the session is an execution and #6294-style false
	// completion must be caught again.
	advisoryPrompt = isAdvisoryPrompt(opts.UserPrompt)

	// markToolUsed records tool activity for the false-completion
	// guards. Shell (bash/shell/powershell/pwsh)/write_file/edit_file represent
	// state-changing progress, so they clear the future-intention stall
	// counter and disarm the advisory exemption (a model that started writing
	// must also finish verifying). Any tool call sets anyToolCalled, which
	// gates the guard's "did nothing" premise — but read-only calls
	// intentionally do NOT reset the counter, so a "read then re-declare"
	// ping-pong still hits the nudge cap and is reported incomplete. Shell
	// aliases must go through IsShellTool or bashCalled never sets and the
	// future-intention guard re-arms on every turn.
	markToolUsed := func(name string) {
		anyToolCalled = true
		switch {
		case IsShellTool(name):
			bashCalled = true
			advisoryPrompt = false
			futureIntentionNudges = 0
		case name == "write_file" || name == "edit_file":
			codeModified = true
			advisoryPrompt = false
			futureIntentionNudges = 0
		}
	}

	for iteration := 0; iteration < opts.MaxIterations; iteration++ {
		// Poll for injected user prompts (non-blocking). Each injected prompt is
		// appended as a {role: user} message so the model sees it as a natural
		// continuation of the conversation. This is checked at the top of each
		// loop iteration so injected messages are included in the next LLM call.
		if opts.InjectCh != nil {
		pollLoop:
			for {
				select {
				case injected, ok := <-opts.InjectCh:
					if !ok {
						opts.InjectCh = nil // channel closed; stop polling
						break
					}
					messages = append(messages, ChatMessage{
						Role:    ChatRoleUser,
						Content: injected,
					})
					emitOutput(opts.OnOutput, InjectedPromptMark+injected)
					// Only a mid-run injection can pull the model off its
					// task; one that lands before the first turn is answered
					// together with the original prompt.
					if iteration > 0 {
						injectReplyPending = true
					}
				default:
					break pollLoop
				}
			}
		}

		// Trim messages to fit context window. If trimming would actually drop
		// turns and a handoff is allowed (queue empty), finish this task with a
		// summary + queue the remaining work as a follow-up task instead —
		// trimming destroys context and tends to degrade the model.
		trimmed := trimMessages(messages, opts.ContextTokens, promptEst)
		if len(trimmed) < len(messages) &&
			opts.EnqueueFollowUp != nil &&
			(opts.ShouldHandoff == nil || opts.ShouldHandoff()) {
			if res, ok := attemptHandoff(ctx, client, opts, trimmed, totalPromptTokens, totalCompletionTokens); ok {
				return res, nil
			}
		}
		messages = trimmed

		// Build request. max_tokens is capped (see maxTokensCap); the optional
		// reasoning budget keeps thinking from consuming that whole cap (#347).
		maxTok := requestMaxTokens(opts.ContextTokens)
		reasoningBudget := requestReasoningBudget(opts.ReasoningBudgetTokens, maxTok)
		req := &ChatRequest{
			Model:       opts.Model,
			Messages:    messages,
			Tools:       toolDefs,
			ToolChoice:  "auto",
			Temperature: DefaultTemperature,
			// Mild penalties to steer local models away from looping on the same
			// phrase. The streaming repetition guard (AccumulateStream) is the hard
			// backstop; these just make the loop less likely in the first place.
			FrequencyPenalty:      ResolveFrequencyPenalty(opts.FrequencyPenalty),
			PresencePenalty:       ResolvePresencePenalty(opts.PresencePenalty),
			RepetitionPenalty:     opts.RepetitionPenalty,
			MaxTokens:             maxTok,
			Stream:                true,
			StreamOptions:         &StreamOptions{IncludeUsage: true},
			ReasoningBudgetTokens: reasoningBudget,
		}

		// Log LLM request for observability (task #6955, §4.7). est_tokens is
		// the calibrated estimate trimming uses; heur_tokens is the raw
		// heuristic (tool definitions included) for comparison with prompt_tok.
		estTokens, heurTokens := promptEst.estimate(messages)
		fmt.Printf("[embedded] iter=%d req start msgs=%d est_tokens=%d heur_tokens=%d max_tokens=%d reasoning_budget=%d\n",
			iteration, len(messages), estTokens, heurTokens, maxTok, reasoningBudget)

		// Accumulate streaming response with automatic retry on transient
		// errors (task #6955, §4.1). When the LLM server drops the connection
		// (restart, overload, network blip), this retries with exponential
		// backoff + health-check recovery instead of immediately failing the
		// task and losing all conversation context.
		// Wrap OnOutput so progress messages from the stream also get a trailing
		// newline (same LineCoalescer contract as discrete emitOutput calls).
		var onProgress func(string)
		if opts.OnOutput != nil {
			onProgress = func(s string) { emitOutput(opts.OnOutput, s) }
		}
		// reasoning_content is tagged (💭 / 3-space indent) inside the client
		// and sent to OnOutput raw so LineCoalescer keeps an open Thinking
		// card while think tokens arrive. Do not route it through emitOutput
		// (that would add a newline per token) or onToken (MAGI salvage is
		// content-only). Content stays a turn-end text block.
		var onReasoning func(string)
		if opts.OnOutput != nil {
			onReasoning = opts.OnOutput
		}
		msg, finishReason, usage, err := client.accumulateStreamWithRetry(ctx, req, defaultRetryConfig, onProgress, nil, onReasoning)
		if err != nil {
			fmt.Printf("[embedded] iter=%d req error=%v\n", iteration, err)
			return &ExecuteResult{
				Result:           "",
				Incomplete:       true,
				IncompleteReason: fmt.Sprintf("API error: %v", err),
				PromptTokens:     totalPromptTokens,
				CompletionTokens: totalCompletionTokens,
				CostUSD:          totalCostUSD,
			}, nil
		}

		// Accumulate token usage
		if usage != nil {
			totalPromptTokens += usage.PromptTokens
			totalCompletionTokens += usage.CompletionTokens
			promptEst.observe(len(messages), heurTokens, usage.PromptTokens)
		}

		// Log LLM response for observability (task #6955, §4.7).
		var pt, ct int64
		if usage != nil {
			pt = usage.PromptTokens
			ct = usage.CompletionTokens
		}
		fmt.Printf("[embedded] iter=%d req done finish=%s prompt_tok=%d completion_tok=%d\n",
			iteration, finishReason, pt, ct)

		// reasoning_content is streamed live via onReasoning. Do not dump
		// msg.ReasoningContent here — that would write the same trace twice.

		// The stream was aborted because the model degenerated into repeating the
		// same phrase (task #6008). Stop the whole task: once a local model starts
		// looping it does not recover, and feeding the garbage back only spreads it.
		// Checked before tool handling so a stray parse of the repeated text can't
		// trigger a bogus tool call.
		//
		// Task #6955, §4.4: before giving up entirely, try a context handoff —
		// the conversation history is still clean (looping text was never appended
		// to messages), so a handoff can salvage the work done so far by asking
		// for a summary + follow-up. If handoff fails or isn't available, fall
		// back to the original incomplete behavior.
		if finishReason == "repetition" {
			if opts.EnqueueFollowUp != nil {
				if res, ok := attemptHandoff(ctx, client, opts, messages, totalPromptTokens, totalCompletionTokens); ok {
					return res, nil
				}
			}
			return &ExecuteResult{
				Result:           "",
				Incomplete:       true,
				IncompleteReason: "degenerate repetition detected (model looping)",
				PromptTokens:     totalPromptTokens,
				CompletionTokens: totalCompletionTokens,
				CostUSD:          totalCostUSD,
			}, nil
		}

		// Degeneration guard: after a SILENT context shift (llama.cpp truncates
		// the prompt instead of returning an error), local models often emit
		// text dense with U+FFFD replacement characters (broken multi-byte /
		// 깨진 한글) and loop on it until max iterations (task #6145). The
		// empty-response guard never fires because the turns are non-empty.
		// Detect the high replacement-char ratio and stop now rather than
		// feeding the garbage back into the context.
		if isDegenerateOutput(msg.Content) || isDegenerateOutput(msg.ReasoningContent) {
			return &ExecuteResult{
				Result:           "",
				Incomplete:       true,
				IncompleteReason: "model output degenerated (likely silent context overflow)",
				PromptTokens:     totalPromptTokens,
				CompletionTokens: totalCompletionTokens,
				CostUSD:          totalCostUSD,
			}, nil
		}

		// Handle tool calls (native function-calling)
		if len(msg.ToolCalls) > 0 {
			// Stuck guard: if the model repeats the exact same tool call(s)
			// (identical name + args) for several turns running, it is making no
			// progress — kill the task instead of letting the context grow until
			// it degenerates. Updated before execution so a repeated rejection
			// (e.g. read_file on an unviewable image) is caught.
			sig := toolCallsSignatureWithRegistry(msg.ToolCalls, toolRegistry)
			if sig != "" && sig == lastToolSig {
				repeatedToolTurns++
			} else {
				repeatedToolTurns = 0
				lastToolSig = sig
			}
			if repeatedToolTurns >= maxRepeatedToolTurns {
				return &ExecuteResult{
					Result:           "",
					Incomplete:       true,
					IncompleteReason: "stuck: repeated identical tool calls with no progress",
					PromptTokens:     totalPromptTokens,
					CompletionTokens: totalCompletionTokens,
					CostUSD:          totalCostUSD,
				}, nil
			}

			// Add assistant message with tool calls to history.
			// Sanitize args first: malformed JSON in tool_calls causes llama.cpp to
			// return HTTP 500 on the very next request (its grammar engine rejects them).
			// Fill empty tool-call IDs before history append so role:tool ToolCallIDs
			// match the assistant message (llama.cpp streaming often omits IDs).
			sanitized := sanitizeToolCallArgs(*msg)
			ensureToolCallIDs(sanitized.ToolCalls, iteration)
			messages = append(messages, sanitized)

			// Surface any narration the model wrote alongside its tool calls (the
			// "말하는 거" — e.g. "Let me check the docs first.").
			if narration := strings.TrimSpace(msg.Content); narration != "" {
				emitOutput(opts.OnOutput, narration)
			}

			// Execute tool calls: pure-read batches (read_file/grep/glob only)
			// run in parallel with bounded concurrency; any write/side-effect
			// tool mixed into the batch forces the whole batch sequential
			// (Phase 3-3 / task #7547). Results keep original tool_call order.
			// spawn_subagents stays sequential and bypasses the 5-minute timeout.
			outcomes := runToolCallBatch(ctx, toolRegistry, sanitized.ToolCalls, iteration, opts, markToolUsed)
			for _, o := range outcomes {
				totalPromptTokens += o.promptTokens
				totalCompletionTokens += o.completionTokens
				totalCostUSD += o.costUSD
				messages = append(messages, o.msg)
			}
			// All tool results are now appended; surface any images read_file
			// produced as a following user message (OpenAI requires tool results
			// to immediately follow the assistant's tool_calls, so images cannot
			// be interleaved above).
			messages = appendPendingImages(messages, toolRegistry)
			thinkingTruncNudges = 0
			continue
		}

		// No native tool calls — check for leaked tool calls in text
		if msg.Content != "" && looksLikeLeakedToolCall(msg.Content) {
			// Try to parse and execute leaked tool calls
			leaked := parseLeakedToolCalls(msg.Content)
			if len(leaked) > 0 {
				// Reconstruct the assistant message so the history carries proper
				// tool_calls instead of raw leaked marker text. Without this, servers
				// that validate tool_call_id matching (vLLM, llama.cpp) reject the
				// next request with 400/500 because role:tool messages don't match
				// any tool_calls in the preceding assistant message (A3/A4).
				toolCalls := make([]ToolCall, 0, len(leaked))
				for _, tc := range leaked {
					toolCalls = append(toolCalls, tc.ToolCall)
				}
				// Sanitize args so malformed JSON doesn't cause HTTP 500 on next request.
				toolCalls = sanitizeLeakedToolCalls(toolCalls)

				// Strip leaked marker blocks from content, keeping only surrounding prose.
				cleanContent := removeLeakedMarkers(msg.Content)

				assistantMsg := ChatMessage{
					Role:      ChatRoleAssistant,
					Content:   cleanContent,
					ToolCalls: toolCalls,
				}
				messages = append(messages, assistantMsg)

				// Surface any narration the model wrote alongside its leaked tool calls.
				if narration := strings.TrimSpace(cleanContent); narration != "" {
					emitOutput(opts.OnOutput, narration)
				}

				// Build a call list, feeding parse errors back immediately so the
				// model can self-repair; remaining valid calls go through the same
				// parallel-safe / sequential batch path as native tool_calls.
				leakedCalls := make([]ToolCall, 0, len(leaked))
				for _, tc := range leaked {
					if _, parseErr := normalizeJSON(tc.Func.Args); parseErr != nil {
						messages = append(messages, ChatMessage{
							Role:       ChatRoleTool,
							Content:    fmt.Sprintf("JSON parse error in arguments for %s: %v. Please retry with valid JSON.", tc.Func.Name, parseErr),
							ToolCallID: tc.ID,
						})
						continue
					}
					leakedCalls = append(leakedCalls, tc.ToolCall)
				}
				if len(leakedCalls) > 0 {
					outcomes := runToolCallBatch(ctx, toolRegistry, leakedCalls, iteration, opts, markToolUsed)
					for _, o := range outcomes {
						totalPromptTokens += o.promptTokens
						totalCompletionTokens += o.completionTokens
						totalCostUSD += o.costUSD
						messages = append(messages, o.msg)
					}
				}
				messages = appendPendingImages(messages, toolRegistry)
				thinkingTruncNudges = 0
				continue
			}
		}

		// Pure text response — check for empty consecutive responses.
		// Do NOT add the empty message to history: it wastes context and does not
		// help the model recover. Instead, inject a nudge so the model knows it
		// should produce output.
		//
		// visible is content with thinking stripped / reasoning-echo removed.
		// Thought-only turns (Qwen/Grok planning in 💭, sometimes also copied
		// into content) must not look like a finished answer to the guards
		// below, or like a future-intention false-completion.
		visible := visibleAnswer(msg.Content, msg.ReasoningContent)
		contentEmpty := visible == ""
		reasoningPresent := strings.TrimSpace(msg.ReasoningContent) != ""

		// Issue #347: the turn spent the whole output cap on reasoning and never
		// reached an answer or tool call. That is an output-cap problem, not a
		// context overflow, so a handoff would only rebuild the same prompt and
		// stall at the same point. Ask for one concrete step in this same
		// conversation instead, up to maxThinkingTruncNudges times; past that,
		// fall through to the handoff/incomplete path below. The truncated
		// reasoning stays out of history (it may be loop output).
		if finishReason == "length" && contentEmpty && reasoningPresent &&
			thinkingTruncNudges < maxThinkingTruncNudges {
			thinkingTruncNudges++
			emitOutput(opts.OnOutput, "⚠️ [추론 길이 초과]: 추론만 하다 출력 한도에서 끊겨 첫 실행 단계부터 진행하도록 요청합니다.")
			// Don't stack identical nudges when the model truncates again.
			nudge := systemReminder(thinkingTruncatedNudgeBody)
			if last := messages[len(messages)-1]; last.Role != ChatRoleUser || last.Content != nudge {
				messages = append(messages, ChatMessage{Role: ChatRoleUser, Content: nudge})
			}
			continue
		}

		// Check for length truncation FIRST, before empty response detection.
		// When the model hits context length limit with finish_reason: "length"
		// and returns empty content, we should report it as a truncation error
		// rather than counting it toward the empty response loop counter.
		//
		// Task #6955, §4.4: try a context handoff first — the history is clean
		// (the truncated output was never appended to messages), so a handoff
		// can salvage the work done so far. Falls back to incomplete on failure.
		if finishReason == "length" && contentEmpty {
			if opts.EnqueueFollowUp != nil {
				if res, ok := attemptHandoff(ctx, client, opts, messages, totalPromptTokens, totalCompletionTokens); ok {
					return res, nil
				}
			}
			return &ExecuteResult{
				Result:           "",
				Incomplete:       true,
				IncompleteReason: "response truncated (max tokens reached)",
				PromptTokens:     totalPromptTokens,
				CompletionTokens: totalCompletionTokens,
				CostUSD:          totalCostUSD,
			}, nil
		}

		if contentEmpty {
			consecutiveEmpty++
			note := msg.streamNote
			if note == "" {
				note = fmt.Sprintf("finish_reason=%q, content had no visible answer", finishReason)
			}
			fmt.Printf("[embedded] iter=%d empty turn: %s\n", iteration, note)

			// A turn with reasoning_content (model still thinking) or an explicit
			// finish_reason "stop" deserves more patience than a hard-empty turn,
			// but must NOT reset the counter to zero: a degenerate model (e.g.
			// after context overflow) can emit garbage reasoning-only turns
			// forever, looping until max iterations while spamming 💭 output.
			limit := 3
			if reasoningPresent || finishReason == "stop" {
				limit = 6
			}

			if consecutiveEmpty >= limit {
				return &ExecuteResult{
					Result:           "",
					Incomplete:       true,
					IncompleteReason: "empty response loop detected (last turn: " + note + ")",
					PromptTokens:     totalPromptTokens,
					CompletionTokens: totalCompletionTokens,
					CostUSD:          totalCostUSD,
				}, nil
			}
			// B7: Skip adding a nudge if the last message is already one — prevents
			// stacking duplicate continue messages when the model keeps
			// returning empty responses. Content is system-reminder-wrapped
			// (Phase 2-2) so equality must use the wrapped form.
			emptyNudge := systemReminder(emptyResponseNudgeBody)
			lastNudge := len(messages) > 0 &&
				messages[len(messages)-1].Role == ChatRoleUser &&
				messages[len(messages)-1].Content == emptyNudge
			if !lastNudge {
				messages = append(messages, ChatMessage{
					Role:    ChatRoleUser,
					Content: emptyNudge,
				})
			}
			continue
		}
		consecutiveEmpty = 0

		// ── Injected-message reply guard (task #10095) ──
		// The first text-only turn after a mid-run injected message is likely a
		// reply to that message, not the end of the original task. Remind the
		// model once to resume; a second text-only turn falls through to the
		// guards below and can complete. Runs before ① because ① is disarmed
		// once any tool has run, which is the usual state mid-run.
		if injectReplyPending {
			injectReplyPending = false
			emitOutput(opts.OnOutput, "⚠️ [주입 메시지 응답 감지]: 주입된 메시지에 답한 뒤 도구 호출 없이 멈춰 원래 작업을 이어 가도록 요청합니다.")
			messages = append(messages, ChatMessage{Role: ChatRoleAssistant, Content: msg.Content})
			messages = append(messages, ChatMessage{
				Role:    ChatRoleUser,
				Content: systemReminder(injectedReplyNudgeBody),
			})
			continue
		}

		// ── Mitigation ①: Future-intention nudge (task #6290 / #6294 / #7751 / #8004) ──
		// If there are no tool calls AND the visible answer (thinking stripped)
		// ends with a future-action declaration ("다시 빌드해보겠습니다",
		// "let me now ~"), do NOT treat it as a completion. Nudge the model to
		// actually do it — but only up to maxFutureIntentionNudges times, after
		// which the task is reported incomplete rather than nudged forever
		// (prevents the #6294 token loop). Thought / reasoning_content is never
		// judged: planning in a 💭 block is not a false-completion.
		//
		// #7751 gates (A)+(C): skip when state-changing tools are unavailable
		// (reset impossible), and skip when bash/write_file/edit_file already
		// ran this session ("일 다 하고 말투만 미래형" is not false-completion).
		//
		// #8004 gates: (P0-1) skip for pure advisory/Q&A prompts while no
		// state-changing tool has run (bash/write re-arms strict mode);
		// (P1-4) skip when ANY tool already ran — the model gathered info and
		// answered, so the "did nothing" premise is false; (P0-2) the codified
		// escape hatch — an explicit "분석·권고이며 추가 실행이 필요 없습니다"
		// declaration with a substantive body completes even with a volitional
		// ending. The escape hatch requires at least one nudge first: the model
		// only learns the phrase from the nudge body, so a first-turn future
		// intention without it still gets nudged (keeps #6294 defense).
		if futureIntentionGuardArmed(writeToolsAllowed, advisoryPrompt, bashCalled, codeModified, anyToolCalled, futureIntentionNudges, visible) {
			futureIntentionNudges++
			if futureIntentionNudges > maxFutureIntentionNudges {
				emitOutput(opts.OnOutput, "⚠️ [미래형 선언 반복]: 선언만 반복하고 실제 실행이 없어 작업을 미완료로 종료합니다.")
				return &ExecuteResult{
					Result:           msg.Content,
					Incomplete:       true,
					IncompleteReason: "model repeatedly declared future actions without executing them",
					PromptTokens:     totalPromptTokens,
					CompletionTokens: totalCompletionTokens,
					CostUSD:          totalCostUSD,
				}, nil
			}
			emitOutput(opts.OnOutput, "⚠️ [미래형 선언 감지]: 미실행 선언이 감지되어 실행 또는 해명을 요청합니다.")
			messages = append(messages, ChatMessage{
				Role:    ChatRoleAssistant,
				Content: msg.Content,
			})
			messages = append(messages, ChatMessage{
				Role:    ChatRoleUser,
				Content: systemReminder(futureIntentionNudgeBody),
			})
			continue
		}

		// ── Mitigation ③: Pause-summary / self-handoff guard (task #6690) ──
		// The model returned no tool calls and its final answer reads as a
		// "paused, will continue later" handoff summary, not a real completion.
		// Treat it as unfinished. First nudge it to keep going in THIS task
		// (cheap, bounded like the future-intention guard); if it persists, route
		// the remainder through the real context handoff so the work is queued as
		// a follow-up — and only if no handoff is available do we report
		// incomplete, never silently mark it complete.
		if isPauseSummary(msg.Content) {
			pauseSummaryNudges++
			if pauseSummaryNudges <= maxPauseSummaryNudges {
				emitOutput(opts.OnOutput, "⚠️ [중단 요약 감지]: 작업이 끝나지 않았습니다. 중단 요약 대신 실제 도구 호출로 계속 진행해주세요.")
				messages = append(messages, ChatMessage{Role: ChatRoleAssistant, Content: msg.Content})
				messages = append(messages, ChatMessage{
					Role: ChatRoleUser,
					Content: systemReminder(
						"아직 작업이 끝나지 않았습니다. '중단 시점' 요약을 작성하지 말고, " +
							"남은 작업을 실제 도구 호출(bash, write_file, mobile_* 등)로 계속 진행해주세요. " +
							"정말로 모든 작업이 끝났다면 무엇을 완료했는지만 명확히 보고해주세요.",
					),
				})
				continue
			}
			// Persisted: hand the remaining work off as a follow-up task rather
			// than abandoning it with a false completion.
			if opts.EnqueueFollowUp != nil && (opts.ShouldHandoff == nil || opts.ShouldHandoff()) {
				if res, ok := attemptHandoff(ctx, client, opts, messages, totalPromptTokens, totalCompletionTokens); ok {
					return res, nil
				}
			}
			emitOutput(opts.OnOutput, "⚠️ [중단 요약 반복]: 작업을 끝내지 않고 중단 요약만 반복하여 미완료로 종료합니다.")
			return &ExecuteResult{
				Result:           msg.Content,
				Incomplete:       true,
				IncompleteReason: "model produced a pause/handoff summary instead of finishing the task",
				PromptTokens:     totalPromptTokens,
				CompletionTokens: totalCompletionTokens,
				CostUSD:          totalCostUSD,
			}, nil
		}

		// ── Mitigation ④: Opt-in incomplete-todo gate (Phase 3-2 / task #7547) ──
		// Structured todos remaining after a content-only turn → nudge up to
		// maxTodoGateNudges times, then incomplete. Empty state (never used
		// todo_write) does NOT fire. Existing guards ①–③ above stay active.
		if opts.TodoGateEnabled && toolRegistry.Todo().HasIncomplete() {
			todoGateNudges++
			pending, inProg := toolRegistry.Todo().IncompleteBuckets()
			if todoGateNudges > maxTodoGateNudges {
				emitOutput(opts.OnOutput, "⚠️ [todo 게이트]: 미완료 todo가 남아 있는데 완료 선언이 반복되어 미완료로 종료합니다.")
				return &ExecuteResult{
					Result:           msg.Content,
					Incomplete:       true,
					IncompleteReason: "incomplete todos remaining after bounded nudges",
					PromptTokens:     totalPromptTokens,
					CompletionTokens: totalCompletionTokens,
					CostUSD:          totalCostUSD,
				}, nil
			}
			emitOutput(opts.OnOutput, "⚠️ [todo 게이트]: 미완료 todo 항목이 남아 있습니다. 계속 진행해주세요.")
			messages = append(messages, ChatMessage{Role: ChatRoleAssistant, Content: msg.Content})
			messages = append(messages, ChatMessage{
				Role:    ChatRoleUser,
				Content: systemReminder(buildTodoGateReminder(pending, inProg)),
			})
			continue
		}

		// Successful completion
		emitOutput(opts.OnOutput, msg.Content)

		return &ExecuteResult{
			Result:           msg.Content,
			PromptTokens:     totalPromptTokens,
			CompletionTokens: totalCompletionTokens,
			CostUSD:          totalCostUSD,
		}, nil
	}

	return &ExecuteResult{
		Result:           "",
		Incomplete:       true,
		IncompleteReason: fmt.Sprintf("max iterations (%d) exceeded", opts.MaxIterations),
		PromptTokens:     totalPromptTokens,
		CompletionTokens: totalCompletionTokens,
		CostUSD:          totalCostUSD,
	}, nil
}

// appendPendingImages drains any images buffered during the turn (by read_file
// reading an image file, or by an MCP tool such as mobile_take_screenshot
// returning an image block) and appends them as a single user message with
// image_url content parts, so a vision-capable model can view them. Returns
// messages unchanged when there are no pending images.
func appendPendingImages(messages []ChatMessage, tr *ToolRegistry) []ChatMessage {
	imgs := tr.DrainPendingImages()
	if len(imgs) == 0 {
		return messages
	}
	parts := make([]ContentPart, 0, len(imgs)+1)
	parts = append(parts, ContentPart{Type: "text", Text: "Attached image(s) from the tool call(s) above:"})
	for _, img := range imgs {
		// Log the optimized image size for debugging context budget issues.
		fmt.Printf("🖼️  image injected: %s (%s, ~%d tokens)\n",
			img.name, FormatImageSize(img.dataURL), EstimateImageTokens(img.dataURL))
		parts = append(parts, ContentPart{
			Type:     "image_url",
			ImageURL: &ImageURL{URL: img.dataURL},
		})
	}
	return append(messages, ChatMessage{Role: ChatRoleUser, ContentParts: parts})
}

// dispatchTool executes a tool call and returns the result.
func dispatchTool(ctx context.Context, tr *ToolRegistry, tc ToolCall, opts ExecuteOptions) (string, error) {
	args, repaired, err := normalizeJSONWithRepairFlag(tc.Func.Args)
	if err != nil {
		return "", fmt.Errorf("JSON parse error for %s: %w", tc.Func.Name, err)
	}

	// Task #7412: when max_tokens cuts a write_file/edit_file call mid-argument,
	// repairTruncatedJSON closes the string and the tool would succeed with a
	// silent prefix ("Wrote N bytes") — leaving a truncated file on disk. Refuse
	// the mutation and tell the model to retry in smaller chunks. bash keeps the
	// #5826 repair path (incomplete command usually fails harmlessly and retries).
	if repaired && isFileMutatingTool(tc.Func.Name) {
		return "", fmt.Errorf(
			"REFUSED: %s arguments were truncated mid-stream (incomplete JSON, often finish_reason=length / max_tokens). "+
				"The file was NOT written. Retry with a smaller payload: write a shorter file, "+
				"split into multiple write_file/edit_file calls, or write a skeleton then edit_file section by section. "+
				"Do not re-emit the same full content in one tool call.",
			tc.Func.Name,
		)
	}

	// Inject sheep_name only for MCP tools whose schema requires it (shepherd's
	// own browser_* tools). External MCP servers with strict unmarshaling reject
	// unknown fields, so blanket injection broke them (task #6142). Optional
	// sheep_name (task_start, issue_execute) selects the target sheep and is
	// left as the model sent it.
	if tr.WantsSheepName(tc.Func.Name) {
		args["sheep_name"] = opts.SheepName
	}

	// Run the tool in a goroutine so a hung tool (e.g. a CDP call stuck
	// mid-navigation) cannot freeze the agent loop forever (task #5985), and so
	// task stop (ctx cancel) interrupts the wait. The ctx is also forwarded to
	// Dispatch so native tools (notably bash) can react to cancellation. On
	// timeout the goroutine may leak, but the loop reports the error and keeps going.
	type toolResult struct {
		result string
		err    error
	}
	done := make(chan toolResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- toolResult{
					result: "",
					err:    fmt.Errorf("tool %s panicked: %v", tc.Func.Name, r),
				}
			}
		}()
		result, err := tr.Dispatch(ctx, tc.Func.Name, args)
		done <- toolResult{result, err}
	}()

	// The watchdog has to be at least as long as the shell tool's own deadline.
	// A model may pass a per-call `timeout` larger than the configured default,
	// and execBash honours it (clamped to the hard ceiling), so the loop must
	// size its wait from that same number — otherwise the loop reports a generic
	// tool timeout while the command was still inside its own budget.
	watchdog := toolDispatchTimeout()
	if IsShellTool(tc.Func.Name) {
		if requested, ok := argInt(args, "timeout"); ok && requested > 0 {
			watchdog = config.ShellDispatchWatchdog(config.ClampBashTimeoutSeconds(requested))
		}
	}

	select {
	case r := <-done:
		return r.result, r.err
	case <-ctx.Done():
		return "", fmt.Errorf("tool %s aborted: %w", tc.Func.Name, ctx.Err())
	case <-time.After(watchdog):
		return "", fmt.Errorf("tool %s timed out after %s", tc.Func.Name, watchdog)
	}
}

// toolDispatchTimeout is the hard upper bound for a single tool call. Browser
// CDP calls are bounded tighter inside internal/browser; this is the backstop
// for anything that slips through (external MCP servers, long shell commands).
// It reads config so it can never be shorter than the shell tool's own
// bash_timeout cap — otherwise a legitimately long build would die here with a
// generic error instead of the shell path's readable timeout message.
func toolDispatchTimeout() time.Duration {
	return config.GetToolDispatchTimeout()
}

// sanitizeToolCallArgs ensures every tool call in the message carries valid JSON
// arguments. If the args are truncated/malformed (a Qwen3 streaming artifact),
// this repairs or replaces them so the next API request does not embed broken
// JSON that causes llama.cpp to return HTTP 500.
func sanitizeToolCallArgs(msg ChatMessage) ChatMessage {
	if len(msg.ToolCalls) == 0 {
		return msg
	}
	sanitized := msg
	sanitized.ToolCalls = make([]ToolCall, len(msg.ToolCalls))
	copy(sanitized.ToolCalls, msg.ToolCalls)

	for i, tc := range sanitized.ToolCalls {
		if tc.Func.Args == "" {
			sanitized.ToolCalls[i].Func.Args = "{}"
			continue
		}
		var probe map[string]interface{}
		if json.Unmarshal([]byte(tc.Func.Args), &probe) == nil {
			continue // already valid JSON
		}
		// Attempt structural repair
		repaired := repairTruncatedJSON(tc.Func.Args)
		if json.Unmarshal([]byte(repaired), &probe) == nil {
			sanitized.ToolCalls[i].Func.Args = repaired
			continue
		}
		// Last resort: empty object (avoids HTTP 500 from llama.cpp grammar parser)
		sanitized.ToolCalls[i].Func.Args = "{}"
	}
	return sanitized
}

// attemptHandoff is called when the conversation has outgrown the context
// window and the queue is idle. It asks the model (with the trimmed history,
// no tools) for a structured completion summary plus a self-contained
// follow-up prompt, queues the follow-up via opts.EnqueueFollowUp, and
// returns a completed ExecuteResult.
//
// Returns ok=false on any failure — empty response, API error, or a summary
// that fails the minimum quality check (too short / missing required sections)
// — so the caller falls back to plain trimming. Handoff must never drop work
// by accepting a degenerate stub.
//
// Instruction quality (Phase 3-1 / task #7547): 9-section structured prompt
// inspired by grok-build full_replace_summary, without introducing in-session
// compaction. The ===NEXT_TASK=== marker and EnqueueFollowUp path are preserved.
func attemptHandoff(ctx context.Context, client *Client, opts ExecuteOptions, trimmed []ChatMessage, promptTokens, completionTokens int64) (*ExecuteResult, bool) {
	msgs := append(append([]ChatMessage{}, trimmed...), ChatMessage{
		Role:    ChatRoleUser,
		Content: buildHandoffInstruction(),
	})

	// Apply the same MaxTokens cap as the main loop (task #6955, §4.3).
	handoffMaxTok := requestMaxTokens(opts.ContextTokens)
	req := &ChatRequest{
		Model:             opts.Model,
		Messages:          msgs,
		Temperature:       DefaultTemperature,
		FrequencyPenalty:  ResolveFrequencyPenalty(opts.FrequencyPenalty),
		PresencePenalty:   ResolvePresencePenalty(opts.PresencePenalty),
		RepetitionPenalty: opts.RepetitionPenalty,
		MaxTokens:         handoffMaxTok,
		Stream:            true,
		StreamOptions:     &StreamOptions{IncludeUsage: true},
	}
	// The summary must not be eaten by reasoning: #10023's summary request
	// thought for ~11K tokens, hit the cap and failed the task. Thinking off
	// wins; otherwise fall back to the same budget as the main loop.
	if opts.HandoffNoThinking {
		req.ChatTemplateKwargs = map[string]interface{}{"enable_thinking": false}
	} else {
		req.ReasoningBudgetTokens = requestReasoningBudget(opts.ReasoningBudgetTokens, handoffMaxTok)
	}
	fmt.Printf("[embedded] handoff req start msgs=%d max_tokens=%d reasoning_budget=%d no_thinking=%t\n",
		len(msgs), handoffMaxTok, req.ReasoningBudgetTokens, opts.HandoffNoThinking)
	msg, _, usage, err := client.AccumulateStream(ctx, req)
	if err != nil || msg == nil || strings.TrimSpace(msg.Content) == "" {
		return nil, false
	}
	if usage != nil {
		promptTokens += usage.PromptTokens
		completionTokens += usage.CompletionTokens
	}

	summary, followUp, ok := parseHandoffResponse(msg.Content)
	if !ok {
		return nil, false
	}
	// Minimum quality gate: thin/unstructured summaries force trim fallback
	// so a follow-up is not queued on a useless handoff.
	if !isHandoffSummaryAcceptable(summary) {
		emitOutput(opts.OnOutput, "⚠️ 핸드오프 요약 품질 미달 — 트리밍으로 폴백합니다.")
		return nil, false
	}

	emitOutput(opts.OnOutput, "⚠️ 컨텍스트 한계 도달 — 작업을 요약하고 마무리합니다.")
	emitOutput(opts.OnOutput, summary)
	if followUp != "" {
		if err := opts.EnqueueFollowUp(followUp); err != nil {
			emitOutput(opts.OnOutput, "⚠️ 후속 작업 큐 추가 실패: "+err.Error())
			// Surface the follow-up in the result so the work isn't lost.
			summary += "\n\n[후속 작업 (큐 추가 실패, 수동 등록 필요)]\n" + followUp
		} else {
			emitOutput(opts.OnOutput, "📋 남은 작업을 후속 작업으로 큐에 추가했습니다.")
		}
	}

	return &ExecuteResult{
		Result:           summary,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
	}, true
}

// truncate cuts a string to maxLen runes and adds "..." if truncated.
// Uses rune-based truncation to avoid cutting multi-byte UTF-8 characters
// (like Korean hangul) mid-byte, which would produce replacement characters (�).
func truncate(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

// maxToolResultChars bounds how many characters of any single tool result are
// stored in message history. Very large outputs (e.g. full file contents printed
// by bash) blow up the context window quickly; truncating here keeps the
// conversation manageable while still giving the model the most important prefix.
//
// read_file (tools.go) deliberately keeps its own output below this limit so the
// paging footer it appends — which lives at the END of the output — is never the
// casualty of this cut. If read_file's output exceeded this limit, the footer
// would be the first thing dropped, hiding the file's tail from the model and
// recreating the deadlock from task #6309.
const maxToolResultChars = 8000

// sanitizeToolResult removes binary control characters (U+0000–U+0008,
// U+000B, U+000C, U+000E–U+001F, U+007F) from tool output before it enters the
// chat history. These characters — common in raw binary file contents, ADB
// dumps, and crash logs returned by bash or MCP tools — cause local models
// (notably Qwen3 via llama.cpp) to emit an immediate EOS on the very next
// turn, producing an empty response with completion_tokens=1. The model sees a
// corrupted token sequence after the control bytes and decides generation is
// finished. Stripping them lets the model process tool results normally.
// Tab (\t), newline (\n), and carriage return (\r) are preserved.
func sanitizeToolResult(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
			return -1 // drop
		}
		if r == 0x7F { // DEL
			return -1
		}
		return r
	}, s)
}

// truncateToolResult limits tool output stored in message history to
// maxToolResultChars. It is the universal backstop every tool result passes
// through. When it has to cut, it appends an ACTIONABLE recovery hint tailored
// to the tool so the model can fetch the hidden remainder instead of dead-ending.
//
// The dead-end was the #6309 failure mode: a tool result silently chopped to its
// first maxToolResultChars characters, with only a "...[truncated N chars]" notice
// that named no way forward. The model re-issued the identical call, saw the
// identical prefix, and the repeated-call guard (maxRepeatedToolTurns) eventually
// killed the task. The read_file fix paged that one tool; this normalizes the same
// escape hatch for EVERY tool whose output is not self-paging (bash, grep, glob,
// MCP tools). read_file (tools.go) keeps its own output below this limit so its
// paging footer — which lives at the END of the output — survives, meaning
// read_file results pass through here unchanged.
//
// Binary control characters are stripped first (sanitizeToolResult) to prevent
// them from poisoning the model's context and causing empty-response loops.
// High-confidence secrets are redacted next (redactSecrets) so API keys / JWTs /
// PEM blocks never persist in chat history after compaction.
func truncateToolResult(s, toolName string) string {
	s = sanitizeToolResult(s)
	s = redactSecrets(s)
	runes := []rune(s)
	if len(runes) <= maxToolResultChars {
		return s
	}
	hidden := len(runes) - maxToolResultChars
	return string(runes[:maxToolResultChars]) + fmt.Sprintf(
		"\n...[truncated %d of %d chars. %s]", hidden, len(runes), truncationHint(toolName))
}

// truncationHint returns tool-specific guidance for retrieving output that
// truncateToolResult had to drop. Each hint names a concrete next action whose
// tool-call signature differs from the call that was just truncated — re-running
// the SAME call would only reproduce the same truncated prefix and re-arm the
// repeated-call stuck guard (task #6309).
//
// The bash branch follows the resolved shell dialect (not GOOS): PowerShell has
// no head/tail/sed and no /tmp, so a POSIX-only hint would just produce another
// failed tool call. Git Bash on Windows keeps the POSIX wording.
func truncationHint(toolName string) string {
	switch {
	case IsShellTool(toolName):
		if ShellUsesPowerShell() {
			return "Only the first part of the output is shown. To see the rest, re-run the " +
				"command narrowing its output — pipe through `Select-Object -First N` / " +
				"`Select-Object -Skip N` or `Get-Content -TotalCount N`, or Select-String " +
				"for what you need — or redirect it to a file (`cmd > $env:TEMP\\out.txt`) and " +
				"open that file with read_file, which pages large files."
		}
		return "Only the first part of the output is shown. To see the rest, re-run the " +
			"command narrowing its output — pipe through head/tail or `sed -n 'START,ENDp'`, " +
			"or grep for what you need — or redirect it to a file (`cmd > /tmp/out.txt`) and " +
			"open that file with read_file, which pages large files."
	case toolName == "grep":
		return "Only the first matches are shown. Narrow the search to surface the relevant " +
			"ones — tighten the pattern or pass a glob filter."
	case toolName == "glob":
		return "Too many matches. Narrow the glob pattern to surface the relevant paths."
	case toolName == "read_file":
		// read_file self-pages and should not reach here; if it ever does, point at
		// its own paging mechanism rather than a generic message.
		return "Call read_file again with a higher offset to continue paging through the file."
	default:
		return "The output was truncated. Re-run the tool requesting a narrower slice to see the rest."
	}
}

// toolArgSummary extracts a short, human-readable summary of a tool call's
// arguments for live output — e.g. the bash command, search pattern, or target
// file path. Returns "" when no well-known argument is present.
func toolArgSummary(args map[string]interface{}) string {
	if args == nil {
		return ""
	}
	for _, key := range []string{"command", "pattern", "path", "file_path", "query", "url"} {
		if v, ok := args[key].(string); ok && v != "" {
			return truncate(v, 80)
		}
	}
	return ""
}

// ensureOutputNL appends a trailing newline if missing. The processor's
// LineCoalescer treats incomplete lines as open and concatenates subsequent
// chunks onto them; discrete logical units (tool headers, result blocks,
// narration, warnings) must therefore end with '\n' or they glue together
// mid-line in the live/persisted output (tasks #7256, #7267).
func ensureOutputNL(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// InjectedPromptMark opens the output line that echoes a prompt injected
// mid-run. Other providers that echo injected prompts use it too.
const InjectedPromptMark = "💬 [주입된 메시지]: "

// emitOutput sends s via onOutput with a guaranteed trailing newline.
func emitOutput(onOutput func(string), s string) {
	if onOutput == nil || s == "" {
		return
	}
	onOutput(ensureOutputNL(s))
}

// toolCallHeader builds the "🔧 name → detail" header line that the web UI
// (OutputViewer.svelte) parses to display a tool call. The arrow separator and
// detail are omitted when there is no summarizable argument. Always ends with
// '\n' so LineCoalescer does not glue the next event onto this line.
func toolCallHeader(name string, args map[string]interface{}) string {
	if summary := toolArgSummary(args); summary != "" {
		return fmt.Sprintf("🔧 %s → %s\n", name, summary)
	}
	return fmt.Sprintf("🔧 %s\n", name)
}

// indentResult formats a tool result preview as an indented block so the web UI
// renders it as a monospace result box (it classifies lines starting with 2+
// spaces as "result"). Returns "" when there is no visible output. Always ends
// with '\n' so the following narration/tool header is not glued mid-line.
// Secrets are redacted before the preview is emitted over SSE so live output
// does not leak keys that would later be scrubbed from history alone.
func indentResult(s string) string {
	s = redactSecrets(s)
	s = strings.TrimRight(s, "\n")
	if strings.TrimSpace(s) == "" {
		return ""
	}
	s = truncate(s, 500)
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = "  " + line
	}
	return strings.Join(lines, "\n") + "\n"
}

// extractAttachedImages scans the user prompt for image file paths in the
// "[Attached files]" block and loads them as base64 data URLs. It returns
// ContentParts with a text part (the prompt text without the attached block)
// followed by image_url parts for each valid image. Returns nil if no images
// are found.
func extractAttachedImages(prompt string) []ContentPart {
	// Match image file paths in the prompt (same regex as MarkPreReadImages).
	matches := imagePathRe.FindAllStringSubmatch(prompt, -1)

	var parts []ContentPart
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		path := m[1]

		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}

		mime := http.DetectContentType(data)
		if !strings.HasPrefix(mime, "image/") {
			continue
		}

		dataURL := optimizeImageForContext(data, mime)
		parts = append(parts, ContentPart{
			Type:     "image_url",
			ImageURL: &ImageURL{URL: dataURL},
		})
	}

	if len(parts) == 0 {
		return nil
	}

	// Prepend text part with the prompt text (attached files block stripped)
	parts = append([]ContentPart{{Type: "text", Text: stripAttachedFilesBlock(prompt)}}, parts...)
	return parts
}

// stripAttachedFilesBlock removes the "[Attached files]" block from the prompt
// so the model sees clean text alongside the actual image content parts.
func stripAttachedFilesBlock(prompt string) string {
	// Match the [Attached files] header and all subsequent "- /path/..." lines
	re := regexp.MustCompile(`(?s)\[Attached files\]\s*\n((?:\s*-\s+.+\n?)+)`)
	stripped := re.ReplaceAllString(prompt, "")
	stripped = strings.TrimSpace(stripped)
	if stripped == "" {
		return prompt // fallback if stripping removes everything
	}
	return stripped
}
