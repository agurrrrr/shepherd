// Package assign holds the pure rules for deciding which provider and model a
// task uses and which idle sheep runs it. It imports only the standard
// library so the queue processor, the manager path and future callers can
// share the rules without an import cycle.
//
// Usage:
//
//	req := assign.Resolve(assign.Sources{
//	    Task:    assign.Pref{Provider: task.ProviderOverride, Model: task.Model},
//	    Issue:   assign.Pref{Provider: issue.Provider, Model: issue.Model},
//	    Project: assign.Pref{Provider: project.DefaultProvider, Model: project.DefaultModel},
//	    Global:  assign.Pref{Provider: globalDefaultProvider},
//	})
//	// req.Provider, req.Model, req.Source ("task" | "issue" | "project" | "global")
//
//	pick := assign.Pick(req, idleSheep, allSheep, assign.Hint{Pinned: pinnedSheepName, Last: lastSheepName})
//	// pick.Sheep, pick.Provider, pick.Model or pick.Reason
//	// (NoSheepForProvider | AllBusy | PinnedBusy | PinnedMissing)
//
// A project, an issue and a sheep store such a preference. Their writers pass
// every change through Pref.Apply, which keeps a stored model next to the
// provider it was chosen for:
//
//	next := assign.Pref{Provider: project.DefaultProvider, Model: project.DefaultModel}.Apply(
//	    assign.Edit{Provider: body.DefaultProvider, Model: body.DefaultModel},
//	    globalDefaultProvider)
//	// {embedded, qwen} + provider "claude"  -> {claude, ""}
//	// {"", ""}         + model "qwen"       -> {globalDefaultProvider, qwen}
package assign

import "time"

// Pref is one level's provider and model preferences. Empty strings mean the
// level does not specify that field.
type Pref struct {
	Provider string
	Model    string
}

// Edit is a change to a stored preference. A nil field is left as it is.
type Edit struct {
	Provider *string
	Model    *string
}

// Apply returns the preference to store after e. A model means something only
// to the provider it was chosen for, so the two are stored together:
//
//   - when the provider changes and e names no model, the model is dropped and
//     the new provider runs its own default;
//   - when the result has a model but no provider, the provider becomes
//     inherited, the one the level below supplies at this moment.
//
// "auto" and "claude" are one provider here (Canonical).
func (p Pref) Apply(e Edit, inherited string) Pref {
	next := p
	if e.Provider != nil {
		next.Provider = *e.Provider
		if e.Model == nil && Canonical(next.Provider) != Canonical(p.Provider) {
			next.Model = ""
		}
	}
	if e.Model != nil {
		next.Model = *e.Model
	}
	if next.Model != "" && next.Provider == "" {
		next.Provider = inherited
	}
	return next
}

// Canonical folds the runtime alias "auto" into "claude", the provider it runs
// on, so auto and claude sheep, requirements, groups and stored models match.
func Canonical(provider string) string {
	if provider == "auto" {
		return "claude"
	}
	return provider
}

// Sources are the preference levels for Resolve, highest priority first.
type Sources struct {
	Task    Pref
	Issue   Pref
	Project Pref
	Global  Pref
}

// Requirement is the resolved provider and model for a task.
type Requirement struct {
	Provider string
	Model    string
	Source   string // "task" | "issue" | "project" | "global"
}

// Resolve picks the provider from the highest level that sets one, then picks
// the model from that level or a higher one. Models below the provider's
// level are ignored because they may belong to a different provider.
//
// The provider is compared literally, including "auto"; folding "auto" into a
// provider group is the caller's job.
func Resolve(s Sources) Requirement {
	levels := []struct {
		name string
		pref Pref
	}{
		{"task", s.Task},
		{"issue", s.Issue},
		{"project", s.Project},
		{"global", s.Global},
	}
	out := Requirement{Source: "global"}
	providerLevel := len(levels) - 1
	for i, l := range levels {
		if l.pref.Provider != "" {
			out.Provider = l.pref.Provider
			out.Source = l.name
			providerLevel = i
			break
		}
	}
	for i := 0; i <= providerLevel; i++ {
		if levels[i].pref.Model != "" {
			out.Model = levels[i].pref.Model
			break
		}
	}
	return out
}

// Sheep is a candidate sheep as seen by Pick.
type Sheep struct {
	Name      string
	Provider  string
	Model     string
	IdleSince time.Time
}

// Hint carries caller-supplied pinning and tie-breakers.
type Hint struct {
	Pinned string
	Last   string
}

// Reason explains why Pick returned no sheep.
type Reason string

const (
	NoSheepForProvider Reason = "no_sheep_for_provider"
	AllBusy            Reason = "all_busy"
	PinnedBusy         Reason = "pinned_busy"
	PinnedMissing      Reason = "pinned_missing"
)

// Choice is the outcome of Pick: either a sheep with its provider and model,
// or a Reason when no sheep can run the task.
type Choice struct {
	Sheep    string
	Provider string
	Model    string
	Reason   Reason
}

// Pick selects an idle sheep for req. idle is the caller-filtered list of
// sheep that may run now; all is the full sheep list so Pick can tell "no
// sheep for this provider" from "all busy".
//
// A pinned sheep is the only candidate: if it is missing Pick returns
// PinnedMissing, if it is not in idle Pick returns PinnedBusy, and if it is
// idle but does not satisfy provider or model Pick returns
// NoSheepForProvider. Pick never falls back to another sheep.
//
// When req.Model is set, a sheep must have the same model or an empty model
// (generalist). Among the candidates, ties break by Hint.Last, then exact
// model match, then longest idle, then name.
func Pick(req Requirement, idle []Sheep, all []Sheep, hint Hint) Choice {
	if hint.Pinned != "" {
		if !containsName(all, hint.Pinned) {
			return Choice{Reason: PinnedMissing}
		}
		for _, s := range idle {
			if s.Name != hint.Pinned {
				continue
			}
			if !eligible(req, s) {
				return Choice{Reason: NoSheepForProvider}
			}
			return choose(req, s)
		}
		return Choice{Reason: PinnedBusy}
	}

	var best *Sheep
	for i := range idle {
		s := &idle[i]
		if !eligible(req, *s) {
			continue
		}
		if best == nil || better(*s, *best, req.Model, hint.Last) {
			best = s
		}
	}
	if best != nil {
		return choose(req, *best)
	}
	for _, s := range all {
		if eligible(req, s) {
			return Choice{Reason: AllBusy}
		}
	}
	return Choice{Reason: NoSheepForProvider}
}

func eligible(req Requirement, s Sheep) bool {
	if s.Provider != req.Provider {
		return false
	}
	return req.Model == "" || s.Model == "" || s.Model == req.Model
}

func choose(req Requirement, s Sheep) Choice {
	model := req.Model
	if model == "" {
		model = s.Model
	}
	return Choice{Sheep: s.Name, Provider: req.Provider, Model: model}
}

func containsName(list []Sheep, name string) bool {
	for _, s := range list {
		if s.Name == name {
			return true
		}
	}
	return false
}

func better(a, b Sheep, reqModel, last string) bool {
	aLast := last != "" && a.Name == last
	bLast := last != "" && b.Name == last
	if aLast != bLast {
		return aLast
	}
	aExact := reqModel != "" && a.Model == reqModel
	bExact := reqModel != "" && b.Model == reqModel
	if aExact != bExact {
		return aExact
	}
	if !a.IdleSince.Equal(b.IdleSince) {
		return a.IdleSince.Before(b.IdleSince)
	}
	return a.Name < b.Name
}
