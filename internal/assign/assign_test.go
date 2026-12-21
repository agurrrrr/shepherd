package assign

import (
	"math/rand"
	"testing"
	"time"
)

func TestResolve(t *testing.T) {
	tests := []struct {
		name string
		in   Sources
		want Requirement
	}{
		{
			name: "empty",
			in:   Sources{},
			want: Requirement{Provider: "", Model: "", Source: "global"},
		},
		{
			name: "task sets both",
			in:   Sources{Task: Pref{Provider: "claude", Model: "opus"}, Global: Pref{Provider: "g", Model: "gm"}},
			want: Requirement{Provider: "claude", Model: "opus", Source: "task"},
		},
		{
			name: "issue beats project and global",
			in:   Sources{Issue: Pref{Provider: "issuep", Model: "issuem"}, Project: Pref{Provider: "projp", Model: "projm"}, Global: Pref{Provider: "g", Model: "gm"}},
			want: Requirement{Provider: "issuep", Model: "issuem", Source: "issue"},
		},
		{
			name: "project beats global",
			in:   Sources{Project: Pref{Provider: "projp", Model: "projm"}, Global: Pref{Provider: "g", Model: "gm"}},
			want: Requirement{Provider: "projp", Model: "projm", Source: "project"},
		},
		{
			name: "global only",
			in:   Sources{Global: Pref{Provider: "g", Model: "gm"}},
			want: Requirement{Provider: "g", Model: "gm", Source: "global"},
		},
		{
			name: "task model only uses project provider",
			in:   Sources{Task: Pref{Model: "taskmodel"}, Project: Pref{Provider: "projp", Model: "projm"}},
			want: Requirement{Provider: "projp", Model: "taskmodel", Source: "project"},
		},
		{
			name: "issue provider ignores project default model",
			in:   Sources{Issue: Pref{Provider: "issuep"}, Project: Pref{Provider: "projp", Model: "projm"}},
			want: Requirement{Provider: "issuep", Model: "", Source: "issue"},
		},
		{
			name: "issue provider takes higher task model",
			in:   Sources{Task: Pref{Model: "taskmodel"}, Issue: Pref{Provider: "issuep"}},
			want: Requirement{Provider: "issuep", Model: "taskmodel", Source: "issue"},
		},
		{
			name: "issue provider uses issue model rather than project model",
			in:   Sources{Issue: Pref{Provider: "issuep", Model: "issuem"}, Project: Pref{Provider: "projp", Model: "projm"}},
			want: Requirement{Provider: "issuep", Model: "issuem", Source: "issue"},
		},
		{
			name: "project provider ignores global model",
			in:   Sources{Project: Pref{Provider: "projp"}, Global: Pref{Provider: "g", Model: "gm"}},
			want: Requirement{Provider: "projp", Model: "", Source: "project"},
		},
		{
			name: "project provider takes higher issue model",
			in:   Sources{Issue: Pref{Model: "issuem"}, Project: Pref{Provider: "projp"}},
			want: Requirement{Provider: "projp", Model: "issuem", Source: "project"},
		},
		{
			name: "auto is literal",
			in:   Sources{Issue: Pref{Provider: "auto"}, Project: Pref{Provider: "claude", Model: "sonnet"}},
			want: Requirement{Provider: "auto", Model: "", Source: "issue"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Resolve(tc.in); got != tc.want {
				t.Fatalf("Resolve(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestPick(t *testing.T) {
	base := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	sheep := func(name, provider, model string, idleMin int) Sheep {
		return Sheep{Name: name, Provider: provider, Model: model, IdleSince: base.Add(-time.Duration(idleMin) * time.Minute)}
	}
	all := []Sheep{
		sheep("a", "claude", "opus", 10),
		sheep("b", "claude", "", 5),
		sheep("c", "claude", "sonnet", 1),
		sheep("d", "opencode", "local", 20),
	}
	req := func(provider, model string) Requirement {
		return Requirement{Provider: provider, Model: model, Source: "project"}
	}

	tests := []struct {
		name string
		req  Requirement
		idle []Sheep
		all  []Sheep
		hint Hint
		want Choice
	}{
		{
			name: "picks only matching provider",
			req:  req("opencode", ""),
			idle: all,
			all:  all,
			want: Choice{Sheep: "d", Provider: "opencode", Model: "local"},
		},
		{
			name: "exact model beats generalist",
			req:  req("claude", "sonnet"),
			idle: all,
			all:  all,
			want: Choice{Sheep: "c", Provider: "claude", Model: "sonnet"},
		},
		{
			name: "generalist allowed when model set",
			req:  req("claude", "haiku"),
			idle: all,
			all:  all,
			want: Choice{Sheep: "b", Provider: "claude", Model: "haiku"},
		},
		{
			name: "mismatched model excluded",
			req:  req("claude", "haiku"),
			idle: []Sheep{sheep("a", "claude", "opus", 10), sheep("c", "claude", "sonnet", 1)},
			all:  []Sheep{sheep("a", "claude", "opus", 10), sheep("c", "claude", "sonnet", 1)},
			want: Choice{Reason: NoSheepForProvider},
		},
		{
			name: "no model picks any provider sheep oldest idle",
			req:  req("claude", ""),
			idle: all,
			all:  all,
			want: Choice{Sheep: "a", Provider: "claude", Model: "opus"},
		},
		{
			name: "no model and empty sheep model returns empty model",
			req:  req("claude", ""),
			idle: []Sheep{sheep("b", "claude", "", 5)},
			all:  all,
			want: Choice{Sheep: "b", Provider: "claude", Model: ""},
		},
		{
			name: "last wins before exact model",
			req:  req("claude", "sonnet"),
			idle: all,
			all:  all,
			hint: Hint{Last: "b"},
			want: Choice{Sheep: "b", Provider: "claude", Model: "sonnet"},
		},
		{
			name: "exact model beats older generalist",
			req:  req("claude", "sonnet"),
			idle: []Sheep{sheep("b", "claude", "", 99), sheep("c", "claude", "sonnet", 1)},
			all:  all,
			want: Choice{Sheep: "c", Provider: "claude", Model: "sonnet"},
		},
		{
			name: "oldest idle beats name",
			req:  req("claude", ""),
			idle: []Sheep{sheep("z", "claude", "", 100), sheep("a", "claude", "", 1)},
			all:  []Sheep{sheep("z", "claude", "", 100), sheep("a", "claude", "", 1)},
			want: Choice{Sheep: "z", Provider: "claude", Model: ""},
		},
		{
			name: "name breaks full tie",
			req:  req("claude", ""),
			idle: []Sheep{sheep("b", "claude", "", 5), sheep("a", "claude", "", 5)},
			all:  []Sheep{sheep("b", "claude", "", 5), sheep("a", "claude", "", 5)},
			want: Choice{Sheep: "a", Provider: "claude", Model: ""},
		},
		{
			name: "pinned idle is chosen",
			req:  req("claude", ""),
			idle: all,
			all:  all,
			hint: Hint{Pinned: "c"},
			want: Choice{Sheep: "c", Provider: "claude", Model: "sonnet"},
		},
		{
			name: "pinned busy does not fall back",
			req:  req("claude", ""),
			idle: []Sheep{sheep("a", "claude", "opus", 10)},
			all:  all,
			hint: Hint{Pinned: "c"},
			want: Choice{Reason: PinnedBusy},
		},
		{
			name: "pinned missing",
			req:  req("claude", ""),
			idle: all,
			all:  all,
			hint: Hint{Pinned: "nobody"},
			want: Choice{Reason: PinnedMissing},
		},
		{
			name: "pinned wrong provider",
			req:  req("claude", ""),
			idle: all,
			all:  all,
			hint: Hint{Pinned: "d"},
			want: Choice{Reason: NoSheepForProvider},
		},
		{
			name: "pinned wrong model",
			req:  req("claude", "haiku"),
			idle: all,
			all:  all,
			hint: Hint{Pinned: "a"},
			want: Choice{Reason: NoSheepForProvider},
		},
		{
			name: "provider with no sheep",
			req:  req("gemini", ""),
			idle: all,
			all:  all,
			want: Choice{Reason: NoSheepForProvider},
		},
		{
			name: "all busy",
			req:  req("claude", ""),
			idle: nil,
			all:  all,
			want: Choice{Reason: AllBusy},
		},
		{
			name: "all busy ignores busy sheep of another provider",
			req:  req("opencode", ""),
			idle: []Sheep{},
			all:  []Sheep{sheep("a", "claude", "", 1), sheep("d", "opencode", "local", 20)},
			want: Choice{Reason: AllBusy},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Pick(tc.req, tc.idle, tc.all, tc.hint); got != tc.want {
				t.Fatalf("Pick = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPickProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	providers := []string{"claude", "opencode", "auto"}
	models := []string{"", "opus", "sonnet", "local"}
	base := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

	for iter := 0; iter < 500; iter++ {
		all := make([]Sheep, 1+rng.Intn(8))
		for i := range all {
			all[i] = Sheep{
				Name:      string(rune('a' + i)),
				Provider:  providers[rng.Intn(len(providers))],
				Model:     models[rng.Intn(len(models))],
				IdleSince: base.Add(-time.Duration(rng.Intn(60)) * time.Minute),
			}
		}
		var idle []Sheep
		for _, s := range all {
			if rng.Intn(2) == 0 {
				idle = append(idle, s)
			}
		}
		req := Requirement{
			Provider: providers[rng.Intn(len(providers))],
			Model:    models[rng.Intn(len(models))],
			Source:   "project",
		}
		last := ""
		if rng.Intn(2) == 0 && len(all) > 0 {
			last = all[rng.Intn(len(all))].Name
		}
		hint := Hint{Last: last}

		got := Pick(req, idle, all, hint)
		if got.Reason == "" {
			found := false
			for _, s := range idle {
				if s.Name == got.Sheep {
					found = true
					if s.Provider != req.Provider {
						t.Fatalf("iter %d: picked sheep provider %q, want %q", iter, s.Provider, req.Provider)
					}
					if req.Model != "" && s.Model != "" && s.Model != req.Model {
						t.Fatalf("iter %d: picked mismatched model %q for %q", iter, s.Model, req.Model)
					}
					break
				}
			}
			if !found {
				t.Fatalf("iter %d: picked sheep %q not in idle list", iter, got.Sheep)
			}
		} else if got.Sheep != "" {
			t.Fatalf("iter %d: reason %q with sheep %q", iter, got.Reason, got.Sheep)
		}

		again := Pick(req, idle, all, hint)
		if again != got {
			t.Fatalf("iter %d: nondeterministic %+v vs %+v", iter, got, again)
		}

		shuffled := append([]Sheep(nil), idle...)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if perm := Pick(req, shuffled, all, hint); perm != got {
			t.Fatalf("iter %d: permutation changed result %+v vs %+v", iter, got, perm)
		}
	}
}
