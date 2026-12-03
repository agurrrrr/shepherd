// Package agentstream parses the NDJSON event streams of the Codex and
// Antigravity CLIs. The worker executors and the single-shot llmcli helpers
// share it, so both read a CLI's output the same way.
//
// A Collector is fed one line at a time. Feed returns the events to show live
// (using the same event shape as grokstream, so the worker's live-output
// renderer works unchanged), and Outcome returns the state of the run so far.
package agentstream

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/agurrrrr/shepherd/internal/grokstream"
)

// Event is a live-output event: Type is thought, text, tool or error.
type Event = grokstream.Event

// Outcome is the result of a run.
type Outcome struct {
	SessionID     string   // id to resume this conversation with
	Result        string   // text of the last answer the agent gave
	FilesModified []string // paths the CLI reported as changed

	PromptTokens     int64
	CompletionTokens int64
	// CumulativeTokens is true when the token counts cover the whole resumed
	// conversation instead of only this run.
	CumulativeTokens bool

	// Finished is true once the CLI sent its closing event.
	Finished bool
	// Failed and Error describe a run the CLI itself reported as failed.
	Failed bool
	Error  string
}

// Collector turns a CLI's stdout lines into live events and an Outcome.
type Collector interface {
	Feed(line string) []Event
	Outcome() Outcome
}

// maxToolDetail bounds the argument shown next to a tool name.
const maxToolDetail = 120

// oneLine flattens s and cuts it to maxToolDetail runes.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= maxToolDetail {
		return s
	}
	return string([]rune(s)[:maxToolDetail]) + "..."
}

// requestIDRe matches the tracing suffix OpenAI adds to error messages. The ids
// are random, so they can contain "429" and make a login error look like a rate
// limit to the queue.
var requestIDRe = regexp.MustCompile(`,? ?(?:cf-ray|request id): [A-Za-z0-9_-]+`)

func cleanError(s string) string {
	return strings.TrimSpace(requestIDRe.ReplaceAllString(s, ""))
}

// appendUnique appends path to list unless it is empty or already there.
func appendUnique(list []string, path string) []string {
	if path == "" {
		return list
	}
	for _, p := range list {
		if p == path {
			return list
		}
	}
	return append(list, path)
}
