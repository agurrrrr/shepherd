package main

import (
	"bufio"
	"bytes"
	"context"
	cryptoRand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/apiclient"
	"github.com/agurrrrr/shepherd/internal/browser"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/daemon"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/desktop"
	"github.com/agurrrrr/shepherd/internal/envutil"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/llmproxy"
	"github.com/agurrrrr/shepherd/internal/manager"
	"github.com/agurrrrr/shepherd/internal/mcp"
	"github.com/agurrrrr/shepherd/internal/names"
	"github.com/agurrrrr/shepherd/internal/project"
	"github.com/agurrrrr/shepherd/internal/queue"
	"github.com/agurrrrr/shepherd/internal/scheduler"
	"github.com/agurrrrr/shepherd/internal/server"
	"github.com/agurrrrr/shepherd/internal/skill"
	"github.com/agurrrrr/shepherd/internal/spec"
	"github.com/agurrrrr/shepherd/internal/taskchanges"
	"github.com/agurrrrr/shepherd/internal/taskrevert"
	"github.com/agurrrrr/shepherd/internal/wiki"
	"github.com/agurrrrr/shepherd/internal/worker"
	"github.com/chzyer/readline"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var (
	version   = "0.6.0"
	buildTime = "unknown"
)

var rootCmd = &cobra.Command{
	Use:   "shepherd [prompt]",
	Short: "AI coding orchestration CLI",
	Long: `shepherd is an AI coding orchestration tool that manages multiple Claude Code sessions.

The shepherd analyzes tasks and assigns them to the appropriate sheep (workers),
with each project having a dedicated worker to carry out the work.

Usage:
  shepherd                           # Interactive mode
  shepherd app                       # Start the server and open the app window
  shepherd "Add login feature"       # Single task execution
  shepherd task "Fix the bug"`,
	Args: cobra.ArbitraryArgs,
	Run: func(cmd *cobra.Command, args []string) {
		if len(args) == 0 {
			// No arguments: enter interactive mode
			runChatMode()
			return
		}
		// Arguments provided: treat as a task
		prompt := strings.Join(args, " ")
		// A bare task reference like "#5630" is a status query, not a new task.
		// Chat mode already handles this via extractTaskID; mirror it here so a
		// non-interactive `shepherd #5630` prints the task's status instead of
		// enqueuing a task whose prompt is literally "#5630". Without this, a
		// polling loop such as `until shepherd #5630 | grep completed` spawns an
		// endless stream of zombie tasks.
		if id := bareTaskRef(prompt); id > 0 {
			printTaskDetail(id)
			return
		}
		executeTask(prompt)
	},
}

// config command
var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Manage configuration",
	Long:  "View or modify shepherd configuration.",
}

var configGetCmd = &cobra.Command{
	Use:   "get <key>",
	Short: "Get a configuration value",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		key := args[0]
		value := config.Get(key)
		if value == nil {
			fmt.Printf("Configuration '%s' not found\n", key)
			return
		}
		fmt.Println(value)
	},
}

var configSetCmd = &cobra.Command{
	Use:   "set <key> <value>",
	Short: "Set a configuration value",
	Args:  cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		key := args[0]
		value := args[1]

		// max_upload_mb is a whole MB count with a ceiling. Validate it here so a
		// typo on the command line is reported now instead of showing up later as
		// an upload that mysteriously fails at the default limit. Store it as a
		// number, not the quoted string the shell handed us.
		var stored interface{} = value
		if key == "max_upload_mb" {
			mb, err := config.NormalizeUploadMB(value)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Invalid value: %v\n", err)
				os.Exit(1)
			}
			stored = mb
		}

		// bash_timeout takes whole seconds ("300") or a duration ("5m"/"10m"), and
		// is stored as normalized seconds. Validate here so `shepherd config set
		// bash_timeout 1Om` (letter O) fails now instead of silently keeping the
		// default while the operator believes they raised it.
		if key == "bash_timeout" {
			secs, err := config.NormalizeBashTimeoutSeconds(value)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Invalid value: %v\n", err)
				os.Exit(1)
			}
			stored = secs
		}

		if err := config.Set(key, stored); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to save configuration: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Configuration '%s' = '%s' saved\n", key, value)
	},
}

// endpoints command — list configured embedded LLM endpoints (for agents
// and humans). Does not print API keys. Used by spawn_subagents flows when
// models need to re-check available endpoint ids (tasks #7728–#7730).
var endpointsCmd = &cobra.Command{
	Use:   "endpoints",
	Short: "List embedded LLM endpoints",
	Long:  "List endpoints from ~/.shepherd/embedded.yaml (id, label, model, enabled, subagent, max_concurrent). API keys are never printed. Use the id field as spawn_subagents endpoint_id (only rows with SUBAGENT=true).",
	Run: func(cmd *cobra.Command, args []string) {
		printEndpointsList()
	},
}

var endpointsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List embedded LLM endpoints",
	Run: func(cmd *cobra.Command, args []string) {
		printEndpointsList()
	},
}

func printEndpointsList() {
	cfg, err := config.LoadEmbeddedConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading embedded config: %v\n", err)
		os.Exit(1)
	}
	activeID := config.GetString("embedded_active_id")
	if len(cfg.Endpoints) == 0 {
		fmt.Println("No embedded endpoints configured (~/.shepherd/embedded.yaml).")
		fmt.Println("Add them via Web UI Settings → Embedded.")
		return
	}
	fmt.Printf("%-22s %-22s %-28s %-8s %-8s %-6s %-8s %s\n",
		"ID", "LABEL", "MODEL", "ENABLED", "SUBAGENT", "ACTIVE", "MAXCONC", "BASE_URL")
	for _, ep := range cfg.Endpoints {
		enabled := "false"
		if ep.Enabled {
			enabled = "true"
		}
		subagent := "false"
		if ep.Subagent {
			subagent = "true"
		}
		active := ""
		if ep.ID == activeID {
			active = "*"
		}
		fmt.Printf("%-22s %-22s %-28s %-8s %-8s %-6s %-8d %s\n",
			ep.ID, ep.Label, ep.Model, enabled, subagent, active, ep.MaxConcurrent, ep.BaseURL)
	}
	fmt.Println()
	fmt.Println("spawn_subagents endpoint_id: prefer the ID column where ENABLED=true and SUBAGENT=true.")
	fmt.Println("Unique label or model is also accepted among subagent-capable endpoints;")
	fmt.Println("do not use systemd unit names or port numbers (those are not shepherd endpoints).")
	fmt.Println("Only the embedded provider supports subagents; toggle Subagent per endpoint in Settings → Embedded.")
	fmt.Printf("Config file: %s\n", config.EmbeddedConfigFile())
}

var configPathCmd = &cobra.Command{
	Use:   "path",
	Short: "Print configuration file path",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println(config.GetConfigPath())
	},
}

// spawn command
var spawnName string
var spawnProvider string
var spawnModel string

func providerModelLabel(provider, model string) string {
	if provider == "" {
		return model
	}
	if model != "" {
		return provider + "/" + model
	}
	return provider
}

func currentTaskLabel(t *ent.Task) string {
	projectName := "-"
	if t.Edges.Project != nil {
		projectName = t.Edges.Project.Name
	}
	return fmt.Sprintf(i18n.T().CLISheepCurrentTaskFmt, t.ID, projectName)
}

func runningTasksBySheep() map[string]*ent.Task {
	m, err := worker.RunningTaskBySheep()
	if err != nil || m == nil {
		return map[string]*ent.Task{}
	}
	return m
}

func runningTaskForProject(projectName string) (*ent.Task, string) {
	for name, t := range runningTasksBySheep() {
		if t.Edges.Project != nil && t.Edges.Project.Name == projectName {
			return t, name
		}
	}
	return nil, ""
}

func sheepLabelsByName() map[string]string {
	labels := map[string]string{}
	if list, err := worker.List(); err == nil {
		for _, s := range list {
			labels[s.Name] = providerModelLabel(string(s.Provider), s.Model)
		}
	}
	if mgr, err := worker.Get(names.ManagerName); err == nil {
		labels[mgr.Name] = providerModelLabel(string(mgr.Provider), mgr.Model)
	}
	return labels
}

func printNoSheepGuideIfNeeded() {
	list, err := worker.List()
	if err == nil && len(list) == 0 {
		fmt.Print(i18n.T().CLINoSheepGuide)
	}
}

var spawnCmd = &cobra.Command{
	Use:   "spawn",
	Short: "Create a new sheep",
	Long:  "Creates a new sheep (worker) with an optional name, provider and model. If no name is specified, one is assigned automatically.",
	Run: func(cmd *cobra.Command, args []string) {
		if !config.IsProviderEnabled(spawnProvider) {
			fmt.Fprintf(os.Stderr, "provider '%s' is disabled in settings\n", spawnProvider)
			os.Exit(1)
		}
		s, err := worker.CreateWithOptions(worker.CreateOptions{
			Name:     spawnName,
			Provider: spawnProvider,
			Model:    spawnModel,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create sheep: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf(i18n.T().CLISpawnCreatedFmt, s.Name, providerModelLabel(string(s.Provider), s.Model))
	},
}

// flock command
var flockCmd = &cobra.Command{
	Use:   "flock",
	Short: "List all sheep",
	Long:  "Displays a list of all currently created sheep (workers).",
	Run: func(cmd *cobra.Command, args []string) {
		sheepList, err := worker.List()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list sheep: %v\n", err)
			os.Exit(1)
		}

		if len(sheepList) == 0 {
			fmt.Println("No sheep found. Create one with 'shepherd spawn'.")
			return
		}

		running := runningTasksBySheep()
		for _, s := range sheepList {
			status := worker.StatusToKorean(s.Status)
			label := providerModelLabel(string(s.Provider), s.Model)
			line := fmt.Sprintf("🐏 %s - %s [%s]", s.Name, status, label)
			if t := running[s.Name]; t != nil {
				line += " " + currentTaskLabel(t)
			}
			fmt.Println(line)
		}
	},
}

// set-provider command
var setProviderCmd = &cobra.Command{
	Use:   "set-provider <sheep-name> <provider>",
	Short: "Change a sheep's AI provider",
	Long:  "Changes the AI provider for a sheep (worker). (claude, opencode, pi, grok, codex, antigravity, auto)",
	Args:  cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		provider := args[1]
		if err := worker.UpdateProvider(name, provider); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to change provider: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("🐏 %s's provider changed to %s\n", name, provider)
	},
}

// rename command
var renameCmd = &cobra.Command{
	Use:   "rename <old-name> <new-name>",
	Short: "Rename a sheep",
	Long:  "Renames a sheep to a user-chosen name. Custom names not in the seeded pool are allowed.",
	Args:  cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		oldName := args[0]
		newName := args[1]
		if err := worker.Rename(oldName, newName); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to rename sheep: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("🐏 %s renamed to %s\n", oldName, newName)
	},
}

// recall command
var recallAll bool

var recallCmd = &cobra.Command{
	Use:   "recall [name]",
	Short: "Terminate a sheep",
	Long:  "Terminates a sheep (worker). Use the --all flag to terminate all sheep.",
	Run: func(cmd *cobra.Command, args []string) {
		if recallAll {
			count, err := worker.DeleteAll()
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to terminate all sheep: %v\n", err)
				os.Exit(1)
			}
			if count == 0 {
				fmt.Println("No sheep to terminate.")
			} else {
				fmt.Printf("🐏 %d sheep terminated\n", count)
			}
			return
		}

		if len(args) == 0 {
			fmt.Fprintln(os.Stderr, "Specify a sheep name or use the --all flag.")
			os.Exit(1)
		}

		name := args[0]
		if err := worker.Delete(name); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to terminate sheep: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("🐏 %s terminated\n", name)
	},
}

// sheep command group
var sheepCmd = &cobra.Command{
	Use:   "sheep",
	Short: "Manage sheep (workers)",
	Long:  "Manage sheep status and operational recovery. Prefer these commands over raw SQL.",
}

var (
	sheepResetClearSession bool
	sheepResetCircuit      bool
)

// sheep reset — safe idle recovery while daemon is running (#7630 / #7633)
var sheepResetCmd = &cobra.Command{
	Use:   "reset <name>",
	Short: "Reset a sheep stuck in error/working to idle",
	Long: `Resets a sheep to idle so its pending queue can resume.

Safe while the daemon is running: refuses if the sheep still owns a live
running task (in-memory or under another live process). Orphan running
tasks (owner_pid==0 or dead PID) are marked failed so they stop eating
concurrency slots. Use this instead of UPDATE sheep SET status='idle' ...

Optional flags:
  --clear-session   clear the session of the thread the sheep ran last
                    (that thread's next run starts a fresh conversation)
  --reset-circuit   zero consecutive_failures (untrip circuit breaker)`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		result, err := worker.Reset(name, worker.ResetOptions{
			ClearSession: sheepResetClearSession,
			ResetCircuit: sheepResetCircuit,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to reset sheep: %v\n", err)
			os.Exit(1)
		}
		if result.AlreadyIdle {
			fmt.Printf("🐏 %s is already idle\n", name)
			if result.ClearedOrphanTasks > 0 {
				fmt.Printf("   cleared %d orphan running task(s)\n", result.ClearedOrphanTasks)
			}
			return
		}
		fmt.Printf("🐏 %s reset: %s → idle\n", name, result.PreviousStatus)
		if result.ClearedSession {
			fmt.Println("   session_id cleared")
		}
		if result.ResetCircuitFailures {
			fmt.Println("   consecutive_failures reset to 0")
		}
		if result.ClearedOrphanTasks > 0 {
			fmt.Printf("   cleared %d orphan running task(s)\n", result.ClearedOrphanTasks)
		}
	},
}

// names command
var namesCmd = &cobra.Command{
	Use:   "names",
	Short: "Manage sheep name pool",
	Long:  "View, add, or remove names from the sheep name pool.",
}

var namesListCmd = &cobra.Command{
	Use:   "list",
	Short: "List name pool",
	Run: func(cmd *cobra.Command, args []string) {
		nameList, err := names.List()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list names: %v\n", err)
			os.Exit(1)
		}

		if len(nameList) == 0 {
			fmt.Println("No names registered.")
			return
		}

		fmt.Println("🐏 Sheep name pool:")
		for i, n := range nameList {
			fmt.Printf("  %2d. %s\n", i+1, n.Name)
		}
		fmt.Printf("\nTotal: %d names\n", len(nameList))
	},
}

var namesAddCmd = &cobra.Command{
	Use:   "add <name> [name2] [name3] ...",
	Short: "Add names",
	Args:  cobra.MinimumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		for _, name := range args {
			if err := names.Add(name); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Failed to add '%s': %v\n", name, err)
			} else {
				fmt.Printf("✅ '%s' added\n", name)
			}
		}
	},
}

var namesRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove a name",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		if err := names.Remove(name); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to remove name: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("🗑️ '%s' removed\n", name)
	},
}

// project command
var projectCmd = &cobra.Command{
	Use:   "project",
	Short: "Manage projects",
	Long:  "Add, remove, or list projects.",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		_ = cmd.Help()
	},
}

var projectAddDesc string

var projectAddCmd = &cobra.Command{
	Use:   "add <name> <path>",
	Short: "Add a project",
	Args:  cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		path := args[1]
		res := project.AddWithResult(name, path, projectAddDesc)
		if res.Project == nil {
			errMsg := "failed to create project"
			if res.Err != nil {
				errMsg = res.Err.Error()
			}
			fmt.Fprintf(os.Stderr, "Failed to add project: %v\n", errMsg)
			os.Exit(1)
		}
		fmt.Printf("📁 %s added (%s)\n", res.Project.Name, res.Project.Path)
		printNoSheepGuideIfNeeded()
	},
}

var projectListCmd = &cobra.Command{
	Use:   "list",
	Short: "List projects",
	Run: func(cmd *cobra.Command, args []string) {
		projects, err := project.List()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list projects: %v\n", err)
			os.Exit(1)
		}

		if len(projects) == 0 {
			fmt.Println("No projects found. Add one with 'shepherd project add'.")
			return
		}

		projectSheep, _ := queue.ProjectSheepNames()
		for _, p := range projects {
			def := providerModelLabel(p.DefaultProvider, p.DefaultModel)
			if def == "" {
				def = "-"
			}
			line := fmt.Sprintf("📁 %s (%s) - %s", p.Name, p.Path, fmt.Sprintf(i18n.T().CLIProjectDefaultsFmt, def))
			if sh := projectSheep[p.ID]; sh != "" {
				line += fmt.Sprintf(" [%s]", sh)
			}
			fmt.Println(line)
		}
	},
}

var projectRemoveForce bool

var projectRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove a project",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		if err := project.Remove(name, projectRemoveForce); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to remove project: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("📁 %s removed\n", name)
	},
}

// skill commands
var (
	skillAddFile     string
	skillAddProject  string
	skillAddDesc     string
	skillAddTags     string
	skillListProject string
)

var skillCmd = &cobra.Command{
	Use:   "skill",
	Short: "Manage skills",
	Long:  "Create, list, show, enable, disable, or remove skills.",
}

var skillListCmd = &cobra.Command{
	Use:   "list",
	Short: "List skills",
	Run: func(cmd *cobra.Command, args []string) {
		var skills []*ent.Skill
		var err error

		if skillListProject != "" {
			skills, err = skill.ListByProject(skillListProject)
		} else {
			skills, err = skill.ListAll()
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list skills: %v\n", err)
			os.Exit(1)
		}

		if len(skills) == 0 {
			fmt.Println("No skills found.")
			return
		}

		fmt.Printf("%-4s %-25s %-8s %-8s %-8s %-8s %s\n", "ID", "NAME", "SCOPE", "ENABLED", "BUNDLED", "EFFORT", "TAGS")
		fmt.Println(strings.Repeat("-", 90))
		for _, s := range skills {
			enabled := "yes"
			if !s.Enabled {
				enabled = "no"
			}
			bundled := ""
			if s.Bundled {
				bundled = "bundled"
			}
			effort := ""
			if s.Effort != "" {
				effort = s.Effort
			}
			tags := ""
			if len(s.Tags) > 0 {
				tags = strings.Join(s.Tags, ", ")
			}
			fmt.Printf("%-4d %-25s %-8s %-8s %-8s %-8s %s\n", s.ID, s.Name, s.Scope, enabled, bundled, effort, tags)
		}
	},
}

var skillAddCmd = &cobra.Command{
	Use:   "add <name> --file <path>",
	Short: "Add a skill from a markdown file",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]

		if skillAddFile == "" {
			fmt.Fprintf(os.Stderr, "Error: --file flag is required\n")
			os.Exit(1)
		}

		content, err := os.ReadFile(skillAddFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to read file: %v\n", err)
			os.Exit(1)
		}

		fm, body, err := skill.ParseSkillFile(string(content))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to parse skill file: %v\n", err)
			os.Exit(1)
		}

		// CLI args override frontmatter
		description := skillAddDesc
		scope := "global"
		var tags []string
		var projectID *int

		effort := ""
		maxTurns := 0
		var disallowedTools []string

		if fm != nil {
			if description == "" {
				description = fm.Description
			}
			if fm.Tags != nil && skillAddTags == "" {
				tags = fm.Tags
			}
			if fm.Scope != "" {
				scope = fm.Scope
			}
			effort = fm.Effort
			maxTurns = fm.MaxTurns
			disallowedTools = fm.DisallowedTools
		}

		if skillAddTags != "" {
			tags = strings.Split(skillAddTags, ",")
			for i := range tags {
				tags[i] = strings.TrimSpace(tags[i])
			}
		}

		if skillAddProject != "" {
			scope = "project"
			p, err := project.Get(skillAddProject)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to find project '%s': %v\n", skillAddProject, err)
				os.Exit(1)
			}
			pid := p.ID
			projectID = &pid
		}

		if body == "" {
			body = string(content)
		}

		sk, err := skill.CreateSkill(projectID, name, description, body, scope, tags, effort, maxTurns, disallowedTools)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create skill: %v\n", err)
			os.Exit(1)
		}

		// Sync to project's .claude/skills/ directory
		if skillAddProject != "" {
			p, _ := project.Get(skillAddProject)
			if p != nil {
				if syncErr := skill.SyncSkillToProject(sk, p.Path); syncErr != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to sync skill to .claude/skills/: %v\n", syncErr)
				} else {
					fmt.Printf("Synced to %s/.claude/skills/%s.md\n", p.Path, sk.Name)
				}
			}
		}

		fmt.Printf("Skill '%s' created (ID: %d, scope: %s)\n", sk.Name, sk.ID, sk.Scope)
	},
}

var skillRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove a skill by name",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		sk, err := findSkillByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		if sk.Bundled {
			fmt.Fprintf(os.Stderr, "Cannot remove bundled skill '%s'\n", name)
			os.Exit(1)
		}
		if err := skill.DeleteSkill(sk.ID); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to remove skill: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Skill '%s' removed\n", name)
	},
}

var skillShowCmd = &cobra.Command{
	Use:   "show <name>",
	Short: "Show skill details",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		sk, err := findSkillByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Name:        %s\n", sk.Name)
		fmt.Printf("ID:          %d\n", sk.ID)
		fmt.Printf("Scope:       %s\n", sk.Scope)
		fmt.Printf("Enabled:     %v\n", sk.Enabled)
		fmt.Printf("Bundled:     %v\n", sk.Bundled)
		if sk.Description != "" {
			fmt.Printf("Description: %s\n", sk.Description)
		}
		if len(sk.Tags) > 0 {
			fmt.Printf("Tags:        %s\n", strings.Join(sk.Tags, ", "))
		}
		if sk.Effort != "" {
			fmt.Printf("Effort:      %s\n", sk.Effort)
		}
		if sk.MaxTurns > 0 {
			fmt.Printf("MaxTurns:    %d\n", sk.MaxTurns)
		}
		if len(sk.DisallowedTools) > 0 {
			fmt.Printf("Disallowed:  %s\n", strings.Join(sk.DisallowedTools, ", "))
		}
		if sk.Edges.Project != nil {
			fmt.Printf("Project:     %s\n", sk.Edges.Project.Name)
		}
		fmt.Printf("\n--- Content ---\n%s\n", sk.Content)
	},
}

var skillEnableCmd = &cobra.Command{
	Use:   "enable <name>",
	Short: "Enable a skill",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		sk, err := findSkillByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		if _, err := skill.ToggleEnabled(sk.ID, true); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to enable skill: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Skill '%s' enabled\n", name)
	},
}

var skillDisableCmd = &cobra.Command{
	Use:   "disable <name>",
	Short: "Disable a skill",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		sk, err := findSkillByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		if _, err := skill.ToggleEnabled(sk.ID, false); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to disable skill: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Skill '%s' disabled\n", name)
	},
}

// findSkillByName finds a skill by name from all skills.
func findSkillByName(name string) (*ent.Skill, error) {
	skills, err := skill.ListAll()
	if err != nil {
		return nil, fmt.Errorf("failed to list skills: %w", err)
	}
	for _, s := range skills {
		if s.Name == name {
			return s, nil
		}
	}
	return nil, fmt.Errorf("skill '%s' not found", name)
}

// schedule commands
var (
	schedAddProject  string
	schedAddCron     string
	schedAddInterval int
	schedAddPrompt   string
	schedListProject string
)

var schedCmd = &cobra.Command{
	Use:   "schedule",
	Short: "Manage schedules",
	Long:  "Create, list, show, enable, disable, remove, or run schedules.",
}

var schedListCmd = &cobra.Command{
	Use:   "list",
	Short: "List schedules",
	Run: func(cmd *cobra.Command, args []string) {
		var schedules []*ent.Schedule
		var err error

		if schedListProject != "" {
			schedules, err = scheduler.ListByProject(schedListProject)
		} else {
			schedules, err = scheduler.ListAll()
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list schedules: %v\n", err)
			os.Exit(1)
		}

		if len(schedules) == 0 {
			fmt.Println("No schedules found.")
			return
		}

		fmt.Printf("%-4s %-20s %-8s %-20s %-8s %-15s %s\n", "ID", "NAME", "TYPE", "SCHEDULE", "ENABLED", "PROJECT", "NEXT_RUN")
		fmt.Println(strings.Repeat("-", 100))
		for _, s := range schedules {
			enabled := "yes"
			if !s.Enabled {
				enabled = "no"
			}
			proj := ""
			if s.Edges.Project != nil {
				proj = s.Edges.Project.Name
			}
			schedExpr := s.CronExpr
			if s.ScheduleType.String() == "interval" {
				schedExpr = fmt.Sprintf("every %ds", s.IntervalSeconds)
			}
			nextRun := "-"
			if s.NextRun != nil {
				nextRun = s.NextRun.Format("2006-01-02 15:04")
			}
			fmt.Printf("%-4d %-20s %-8s %-20s %-8s %-15s %s\n", s.ID, s.Name, s.ScheduleType, schedExpr, enabled, proj, nextRun)
		}
	},
}

var schedAddCmd = &cobra.Command{
	Use:   "add <name>",
	Short: "Add a schedule",
	Long: `Add a schedule for a project.

Examples:
  shepherd schedule add daily-review --project myapp --cron "0 9 * * *" --prompt "Review open issues"
  shepherd schedule add health-check --project myapp --interval 3600 --prompt "Check app health"`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]

		if schedAddProject == "" {
			fmt.Fprintf(os.Stderr, "Error: --project flag is required\n")
			os.Exit(1)
		}
		if schedAddPrompt == "" {
			fmt.Fprintf(os.Stderr, "Error: --prompt flag is required\n")
			os.Exit(1)
		}
		if schedAddCron == "" && schedAddInterval == 0 {
			fmt.Fprintf(os.Stderr, "Error: --cron or --interval flag is required\n")
			os.Exit(1)
		}

		proj, err := project.Get(schedAddProject)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to find project '%s': %v\n", schedAddProject, err)
			os.Exit(1)
		}

		schedType := "cron"
		if schedAddInterval > 0 {
			schedType = "interval"
		}

		s, err := scheduler.CreateSchedule(proj.ID, name, schedAddPrompt, schedType, schedAddCron, schedAddInterval)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create schedule: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Schedule '%s' created (ID: %d, type: %s, project: %s)\n", s.Name, s.ID, s.ScheduleType, schedAddProject)
	},
}

var schedRemoveCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove a schedule by name",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		s, err := findScheduleByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		if err := scheduler.DeleteSchedule(s.ID); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to remove schedule: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Schedule '%s' removed\n", name)
	},
}

var schedShowCmd = &cobra.Command{
	Use:   "show <name>",
	Short: "Show schedule details",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		s, err := findScheduleByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Name:        %s\n", s.Name)
		fmt.Printf("ID:          %d\n", s.ID)
		fmt.Printf("Type:        %s\n", s.ScheduleType)
		if s.CronExpr != "" {
			fmt.Printf("Cron:        %s\n", s.CronExpr)
		}
		if s.IntervalSeconds > 0 {
			fmt.Printf("Interval:    %ds\n", s.IntervalSeconds)
		}
		fmt.Printf("Enabled:     %v\n", s.Enabled)
		if s.Edges.Project != nil {
			fmt.Printf("Project:     %s\n", s.Edges.Project.Name)
		}
		if s.LastRun != nil {
			fmt.Printf("Last Run:    %s\n", s.LastRun.Format("2006-01-02 15:04:05"))
		}
		if s.NextRun != nil {
			fmt.Printf("Next Run:    %s\n", s.NextRun.Format("2006-01-02 15:04:05"))
		}
		fmt.Printf("Created:     %s\n", s.CreatedAt.Format("2006-01-02 15:04:05"))
		fmt.Printf("\n--- Prompt ---\n%s\n", s.Prompt)
	},
}

var schedEnableCmd = &cobra.Command{
	Use:   "enable <name>",
	Short: "Enable a schedule",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		s, err := findScheduleByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		if _, err := scheduler.ToggleEnabled(s.ID, true); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to enable schedule: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Schedule '%s' enabled\n", name)
	},
}

var schedDisableCmd = &cobra.Command{
	Use:   "disable <name>",
	Short: "Disable a schedule",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		s, err := findScheduleByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		if _, err := scheduler.ToggleEnabled(s.ID, false); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to disable schedule: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Schedule '%s' disabled\n", name)
	},
}

var schedRunCmd = &cobra.Command{
	Use:   "run <name>",
	Short: "Run a schedule immediately",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		name := args[0]
		s, err := findScheduleByName(name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		t, err := scheduler.RunNow(s.ID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to run schedule: %v\n", err)
			os.Exit(1)
		}
		if t == nil {
			fmt.Println("Schedule triggered but no task was created (the schedule has no project)")
			return
		}
		fmt.Printf("Schedule '%s' triggered, task #%d created\n", name, t.ID)
	},
}

// findScheduleByName finds a schedule by name from all schedules.
func findScheduleByName(name string) (*ent.Schedule, error) {
	schedules, err := scheduler.ListAll()
	if err != nil {
		return nil, fmt.Errorf("failed to list schedules: %w", err)
	}
	for _, s := range schedules {
		if s.Name == name {
			return s, nil
		}
	}
	return nil, fmt.Errorf("schedule '%s' not found", name)
}

// task command
var taskCmd = &cobra.Command{
	Use:   "task [prompt]",
	Short: "Request a task or manage tasks",
	Long: `Requests a task from the shepherd, or manage tasks with subcommands.

Subcommands:
  stop <id>       Stop a running task
  cancel-all      Cancel all running and pending tasks
  detail <id>     Show detailed information about a task
  diff <id>       Show the checkpoint diff of a task
  revert <id>     Revert a finished task's changes (--dry-run, --undo, --yes)

Examples:
  shepherd task "Fix the bug"
  shepherd task stop 123
  shepherd task cancel-all
  shepherd task detail 123
  shepherd task diff 123 --patch
  shepherd task revert 123 --dry-run`,
	Run: func(cmd *cobra.Command, args []string) {
		if len(args) == 0 {
			cmd.Help()
			return
		}
		prompt := strings.Join(args, " ")
		executeTask(prompt)
	},
}

var queueCmd = &cobra.Command{
	Use:   "queue",
	Short: "Manage task queue",
}

var queueAddThread int

var queueAddCmd = &cobra.Command{
	Use:   "add <project> <prompt>",
	Short: "Add a task to the queue",
	Long:  "Adds a task to the queue of the specified project. The processor assigns an idle sheep and executes it automatically.\nThe task joins the project's default thread unless --thread names another thread of the project (see `shepherd thread list`).",
	Args:  cobra.MinimumNArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]
		prompt := strings.Join(args[1:], " ")

		// Look up project
		proj, err := project.Get(projectName)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to find project: %v\n", err)
			os.Exit(1)
		}

		// Create task
		t, err := queue.CreateTask(prompt, 0, proj.ID, queue.ThreadSel{ThreadID: queueAddThread})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create task: %v\n", err)
			os.Exit(1)
		}

		pendingCount, _ := queue.CountPendingTasksByProject(proj.ID)
		fmt.Printf("📋 Task #%d added to queue\n", t.ID)
		fmt.Printf("   Project: %s\n", projectName)
		fmt.Printf("   Pending: %d\n", pendingCount)
		fmt.Println("   Will be executed automatically in the TUI.")
		printNoSheepGuideIfNeeded()
	},
}

var queueListCmd = &cobra.Command{
	Use:   "list",
	Short: "List pending tasks",
	Run: func(cmd *cobra.Command, args []string) {
		tasks, err := queue.ListTasksByStatus(task.StatusPending)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list tasks: %v\n", err)
			os.Exit(1)
		}

		if len(tasks) == 0 {
			fmt.Println("No pending tasks.")
			return
		}

		fmt.Printf("📋 Pending tasks (%d):\n", len(tasks))
		for _, t := range tasks {
			sheepName := "-"
			projectName := "-"
			if t.Edges.Sheep != nil {
				sheepName = t.Edges.Sheep.Name
			}
			if t.Edges.Project != nil {
				projectName = t.Edges.Project.Name
			}
			prompt := t.Prompt
			if len(prompt) > 50 {
				prompt = prompt[:50] + "..."
			}
			fmt.Printf("  #%d [%s → %s] %s\n", t.ID, sheepName, projectName, prompt)
		}
	},
}

var threadCmd = &cobra.Command{
	Use:   "thread",
	Short: "Inspect the conversations (threads) of a project",
}

var threadListCmd = &cobra.Command{
	Use:   "list <project>",
	Short: "List the threads of a project",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		proj, err := project.Get(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to find project: %v\n", err)
			os.Exit(1)
		}
		threads, err := queue.ListThreads(context.Background(), db.Client(), proj.ID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list threads: %v\n", err)
			os.Exit(1)
		}
		if len(threads) == 0 {
			fmt.Println("No threads.")
			return
		}
		fmt.Printf("%-6s %-9s %-7s %-8s %-19s %-16s %-7s %s\n", "ID", "KIND", "STATUS", "MERGE", "LAST ACTIVITY", "RUNNING", "PENDING", "TITLE")
		for _, t := range threads {
			kind := string(t.Thread.Kind)
			if t.IssueID > 0 {
				kind = fmt.Sprintf("issue#%d", t.IssueID)
			}
			running := "-"
			if t.RunningTaskID > 0 {
				running = fmt.Sprintf("#%d %s", t.RunningTaskID, t.RunningSheep)
			}
			fmt.Printf("%-6d %-9s %-7s %-8s %-19s %-16s %-7d %s\n",
				t.Thread.ID, kind, t.Thread.Status, t.Thread.MergeState,
				t.LastActivity.Format("2006-01-02 15:04:05"), running, t.PendingCount, t.Thread.Title)
		}
	},
}

var queueImportIssuesCmd = &cobra.Command{
	Use:   "import-issues <project> <YouTrackProject> [query]",
	Short: "Import issues from issue tracker into the task queue",
	Long: `Fetches issues from YouTrack and adds them to the specified shepherd project's task queue.

Examples:
  shepherd queue import-issues bori BORI "State: Open"
  shepherd queue import-issues bori BORI "State: InProgress"`,
	Args: cobra.MinimumNArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]
		youtrackProject := args[1]
		youtrackQuery := ""
		if len(args) > 2 {
			youtrackQuery = strings.Join(args[2:], " ")
		}

		// Look up project
		proj, err := project.Get(projectName)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to find project: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("🔍 Fetching YouTrack issues... (project: %s", youtrackProject)
		if youtrackQuery != "" {
			fmt.Printf(", query: %s", youtrackQuery)
		}
		fmt.Println(")")

		// Fetch issues and create tasks through the shepherd
		prompt := fmt.Sprintf(`Fetch issues from YouTrack and add each one as a task.

1. Use mcp__atsel-mcp__list_issues tool to fetch issues
   - project: %s
   - query: %s
   - max: 10

2. For each fetched issue, use mcp__shepherd__task_start tool to add a task
   - project_name: %s
   - prompt: "[IssueID] Issue title\n\nIssue description" format

The queue chooses an idle sheep for each task. Report the list of fetched issues and how many tasks were added.`, youtrackProject, youtrackQuery, projectName)

		// Execute shepherd (MCP settings are applied automatically inside ExecuteInteractive)
		opts := worker.DefaultInteractiveOptions(
			func(text string) {
				fmt.Print(text)
			},
			nil,
		)

		result, err := worker.ExecuteInteractive(names.ManagerName, prompt, opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nFailed to import issues: %v\n", err)
			os.Exit(1)
		}

		fmt.Println()
		fmt.Println(result.Result)

		// Check pending task count
		pendingCount, _ := queue.CountPendingTasksByProject(proj.ID)
		fmt.Printf("\n📋 Project '%s' pending tasks: %d\n", projectName, pendingCount)
	},
}

var queueCancelCmd = &cobra.Command{
	Use:   "cancel <id>",
	Short: "Cancel a pending task",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		id, err := strconv.Atoi(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid task ID: %s\n", args[0])
			os.Exit(1)
		}

		t, err := queue.GetTask(id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Task not found: %v\n", err)
			os.Exit(1)
		}

		if t.Status != task.StatusPending {
			fmt.Fprintf(os.Stderr, "Task #%d is not pending (status: %s). Use 'shepherd task stop %d' for running tasks.\n", id, t.Status, id)
			os.Exit(1)
		}

		if err := queue.CancelPendingTask(id); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to cancel task: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("📋 Task #%d cancelled.\n", id)
	},
}

var queueClearCmd = &cobra.Command{
	Use:   "clear",
	Short: "Cancel all pending tasks",
	Run: func(cmd *cobra.Command, args []string) {
		count, err := queue.CancelPendingTasks()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to clear queue: %v\n", err)
			os.Exit(1)
		}

		if count == 0 {
			fmt.Println("No pending tasks to cancel.")
		} else {
			fmt.Printf("📋 %d pending task(s) cancelled.\n", count)
		}
	},
}

var taskStopCmd = &cobra.Command{
	Use:   "stop <id>",
	Short: "Stop a running task",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		id, err := strconv.Atoi(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid task ID: %s\n", args[0])
			os.Exit(1)
		}

		t, err := queue.GetTask(id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Task not found: %v\n", err)
			os.Exit(1)
		}

		if t.Status != task.StatusRunning {
			fmt.Fprintf(os.Stderr, "Task #%d is not running (status: %s).\n", id, t.Status)
			os.Exit(1)
		}

		if t.Edges.Sheep == nil {
			fmt.Fprintf(os.Stderr, "Task #%d has no assigned sheep.\n", id)
			os.Exit(1)
		}

		// The provider process lives in the daemon, so the daemon must do the
		// stop. A stop in this CLI process found no process to kill and
		// always failed. Without a daemon, StopTaskByID closes the orphan row.
		if daemon.IsRunning() {
			if _, err := mcp.CallDaemonTool("task_stop", map[string]interface{}{
				"task_id": id,
				"reason":  "stopped by user",
			}); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to stop task: %v\n", err)
				os.Exit(1)
			}
		} else if err := queue.StopTaskByID(id, "stopped by user"); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to stop task: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("🛑 Task #%d stopped.\n", id)
	},
}

var taskDetailCmd = &cobra.Command{
	Use:   "detail <id>",
	Short: "Show detailed information about a task",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		id, err := strconv.Atoi(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid task ID: %s\n", args[0])
			os.Exit(1)
		}
		printTaskDetail(id)
	},
}

var taskDiffCmd = &cobra.Command{
	Use:   "diff <id>",
	Short: "Show the checkpoint diff of a task",
	Long: `Shows the files a task changed between its start and end checkpoint snapshots.
Works without the daemon because it reads the database and runs git directly.

By default a per-file summary (like git diff --stat) is printed.
Use --patch to print a patch that can be fed to git apply, --file to print one
file's unified diff, or --live to compare a running task with the current
working tree.

Examples:
  shepherd task diff 123
  shepherd task diff 123 --patch
  shepherd task diff 123 --file internal/server/server.go
  shepherd task diff 123 --live`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		id, err := strconv.Atoi(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid task ID: %s\n", args[0])
			os.Exit(1)
		}
		live, _ := cmd.Flags().GetBool("live")
		patch, _ := cmd.Flags().GetBool("patch")
		file, _ := cmd.Flags().GetString("file")
		if patch && file != "" {
			fmt.Fprintln(os.Stderr, "--patch and --file cannot be used together")
			os.Exit(1)
		}

		t, err := queue.GetTask(id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Task not found: %v\n", err)
			os.Exit(1)
		}

		cs := taskchanges.Build(context.Background(), t, live)
		if !cs.Available {
			fmt.Fprintf(os.Stderr, "Changes unavailable: %s\n", cs.Reason)
			os.Exit(1)
		}

		if cs.Warning != "" {
			fmt.Fprintf(os.Stderr, "⚠️  %s\n", cs.Warning)
		}
		if len(cs.RepositoriesMissing) > 0 {
			fmt.Fprintf(os.Stderr, "⚠️  Repositories missing, changes not shown: %s\n",
				strings.Join(cs.RepositoriesMissing, ", "))
		}

		if patch {
			raw, _, err := cs.Patch(context.Background(), 0)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to build patch: %v\n", err)
				os.Exit(1)
			}
			fmt.Print(raw)
			return
		}

		if file != "" {
			found := false
			for _, f := range cs.Files {
				if f.Path == file || f.OldPath == file {
					found = true
					break
				}
			}
			if !found {
				fmt.Fprintf(os.Stderr, "File not in task changes: %s\n", file)
				os.Exit(1)
			}
			raw, err := cs.FileDiff(context.Background(), file)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to read diff: %v\n", err)
				os.Exit(1)
			}
			fmt.Print(raw)
			return
		}

		printTaskDiffStat(cs)
	},
}

var taskRevertCmd = &cobra.Command{
	Use:   "revert <id>",
	Short: "Revert a finished task's working-tree changes",
	Long: `Reverts the changes a finished task made, using a 3-way merge so edits made
after the task on other lines survive. Only the working tree changes; commits,
the index, and HEAD are untouched. The result stays uncommitted for you to
review.

Use --dry-run to see the files without changing anything, --undo to restore
the state before the revert, or --yes to skip the confirmation prompt.`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		id, err := strconv.Atoi(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid task ID: %s\n", args[0])
			os.Exit(1)
		}
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		yes, _ := cmd.Flags().GetBool("yes")
		undo, _ := cmd.Flags().GetBool("undo")
		if undo && (dryRun || yes) {
			fmt.Fprintln(os.Stderr, "--undo cannot be combined with --dry-run or --yes")
			os.Exit(1)
		}
		runTaskRevert(id, dryRun, yes, undo)
	},
}

type revertFileInfo struct {
	Path      string
	OldPath   string
	Status    string
	Additions int
	Deletions int
	Binary    bool
}

func runTaskRevert(id int, dryRun, yes, undo bool) {
	if daemon.IsRunning() {
		runTaskRevertRemote(id, dryRun, yes, undo)
		return
	}

	t, err := queue.GetTask(id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Task not found: %v\n", err)
		os.Exit(1)
	}

	if undo {
		result, err := taskrevert.Undo(context.Background(), t)
		if err != nil {
			reportRevertFailure(err)
			os.Exit(1)
		}
		fmt.Printf(i18n.T().Revert.UndoDoneFmt+"\n", id)
		printRevertFiles(convertCheckpointFiles(result))
		fmt.Println(i18n.T().Revert.UndoUncommittedNote)
		return
	}

	if dryRun {
		result, err := taskrevert.Revert(context.Background(), t, true)
		if err != nil {
			reportRevertFailure(err)
			os.Exit(1)
		}
		fmt.Printf(i18n.T().Revert.PreviewHeaderFmt+"\n", id)
		printRevertFiles(convertCheckpointFiles(result))
		return
	}

	if !yes {
		preview, err := taskrevert.Revert(context.Background(), t, true)
		if err != nil {
			reportRevertFailure(err)
			os.Exit(1)
		}
		if !preview.Changed {
			fmt.Println(i18n.T().Revert.NoFilesToChange)
			return
		}
		printRevertPreview(preview)
		if !confirmRevert() {
			fmt.Println(i18n.T().Revert.Cancelled)
			return
		}
	}

	result, err := taskrevert.Revert(context.Background(), t, false)
	if err != nil {
		reportRevertFailure(err)
		os.Exit(1)
	}
	fmt.Printf(i18n.T().Revert.DoneFmt+"\n", id)
	printRevertFiles(convertCheckpointFiles(result))
	fmt.Println(i18n.T().Revert.UncommittedNote)
}

func runTaskRevertRemote(id int, dryRun, yes, undo bool) {
	client := newCLIAPIClient()

	if undo {
		result, err := client.UndoRevertTask(id)
		if err != nil {
			reportRevertFailure(err)
			os.Exit(1)
		}
		fmt.Printf(i18n.T().Revert.UndoDoneFmt+"\n", id)
		printRevertFiles(convertAPIFiles(result.Files))
		fmt.Println(i18n.T().Revert.UndoUncommittedNote)
		return
	}

	if dryRun {
		result, err := client.RevertTask(id, true)
		if err != nil {
			reportRevertFailure(err)
			os.Exit(1)
		}
		fmt.Printf(i18n.T().Revert.PreviewHeaderFmt+"\n", id)
		printRevertFiles(convertAPIFiles(result.Files))
		return
	}

	if !yes {
		preview, err := client.RevertTask(id, true)
		if err != nil {
			reportRevertFailure(err)
			os.Exit(1)
		}
		if len(preview.Files) > 0 {
			printRevertPreviewRemote(preview)
		} else {
			fmt.Println(i18n.T().Revert.NoFilesToChange)
			return
		}
		if !confirmRevert() {
			fmt.Println(i18n.T().Revert.Cancelled)
			return
		}
	}

	result, err := client.RevertTask(id, false)
	if err != nil {
		reportRevertFailure(err)
		os.Exit(1)
	}
	fmt.Printf(i18n.T().Revert.DoneFmt+"\n", id)
	printRevertFiles(convertAPIFiles(result.Files))
	fmt.Println(i18n.T().Revert.UncommittedNote)
}

func newCLIAPIClient() *apiclient.Client {
	client := apiclient.New()
	if secret := config.GetString("auth_jwt_secret"); secret != "" {
		if token, err := server.GenerateAccessToken(config.GetString("auth_username"), secret, time.Hour); err == nil {
			client.SetToken(token)
		}
	}
	return client
}

func printRevertPreview(result *taskrevert.Result) {
	fmt.Println(i18n.T().Revert.FilesReturnHeader)
	printRevertFiles(convertCheckpointFiles(result))
	fmt.Println(i18n.T().Revert.UncommittedNote)
}

func printRevertPreviewRemote(result *apiclient.RevertResult) {
	fmt.Println(i18n.T().Revert.FilesReturnHeader)
	printRevertFiles(convertAPIFiles(result.Files))
	fmt.Println(i18n.T().Revert.UncommittedNote)
}

func printRevertFiles(files []revertFileInfo) {
	if len(files) == 0 {
		fmt.Println(i18n.T().Revert.NoChangedFiles)
		return
	}
	for _, f := range files {
		path := f.Path
		if f.OldPath != "" {
			path = f.OldPath + " -> " + f.Path
		}
		counts := fmt.Sprintf("+%d -%d", f.Additions, f.Deletions)
		if f.Binary {
			counts = "binary"
		}
		fmt.Printf(" %s | %s (%s)\n", path, counts, f.Status)
	}
}

func convertCheckpointFiles(result *taskrevert.Result) []revertFileInfo {
	files := make([]revertFileInfo, 0, len(result.Files))
	for _, f := range result.Files {
		files = append(files, revertFileInfo{
			Path: f.Path, OldPath: f.OldPath, Status: f.Status,
			Additions: f.Additions, Deletions: f.Deletions, Binary: f.Binary,
		})
	}
	return files
}

func convertAPIFiles(files []apiclient.RevertFile) []revertFileInfo {
	out := make([]revertFileInfo, 0, len(files))
	for _, f := range files {
		out = append(out, revertFileInfo{
			Path: f.Path, OldPath: f.OldPath, Status: f.Status,
			Additions: f.Additions, Deletions: f.Deletions, Binary: f.Binary,
		})
	}
	return out
}

func confirmRevert() bool {
	fmt.Print(i18n.T().Revert.ConfirmPrompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

func reportRevertFailure(err error) {
	fmt.Fprintf(os.Stderr, "❌ %v\n", err)
	var apiErr *apiclient.RevertError
	if errors.As(err, &apiErr) && len(apiErr.Conflicts) > 0 {
		printConflictFiles(apiErr.Conflicts)
		return
	}
	var localErr *taskrevert.Error
	if errors.As(err, &localErr) && len(localErr.Conflicts) > 0 {
		printConflictFiles(localErr.Conflicts)
	}
}

func printConflictFiles(paths []string) {
	fmt.Fprintln(os.Stderr, i18n.T().Revert.ConflictFilesHeader)
	for _, path := range paths {
		fmt.Fprintf(os.Stderr, "  %s\n", path)
	}
}

func printTaskDiffStat(cs *taskchanges.ChangeSet) {
	for _, f := range cs.Files {
		counts := fmt.Sprintf("+%d -%d", f.Additions, f.Deletions)
		if f.Binary {
			counts = "binary"
		}
		path := f.Path
		if f.OldPath != "" {
			path = f.OldPath + " -> " + f.Path
		}
		fmt.Printf(" %s | %s (%s)\n", path, counts, f.Status)
	}
	fmt.Printf("\n%d file(s) changed, +%d -%d (checkpoint)\n",
		len(cs.Files), cs.Additions, cs.Deletions)

	if len(cs.Commits) > 0 {
		fmt.Println("\nCommits during task:")
		for _, commit := range cs.Commits {
			short := commit.Hash
			if len(short) > 7 {
				short = short[:7]
			}
			fmt.Printf("  %s %s\n", short, commit.Subject)
		}
	}
}

var taskCancelAllCmd = &cobra.Command{
	Use:   "cancel-all",
	Short: "Cancel all running and pending tasks",
	Run: func(cmd *cobra.Command, args []string) {
		// Stop running tasks' processes first
		runningTasks, _ := queue.ListTasksByStatus(task.StatusRunning)
		for _, t := range runningTasks {
			if t.Edges.Sheep != nil {
				_, _ = worker.StopTask(t.Edges.Sheep.Name)
			}
		}

		runningCount, err := queue.CancelRunningTasks()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to cancel running tasks: %v\n", err)
		}

		pendingCount, err := queue.CancelPendingTasks()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to cancel pending tasks: %v\n", err)
		}

		total := runningCount + pendingCount
		if total == 0 {
			fmt.Println("No active tasks to cancel.")
		} else {
			fmt.Printf("🛑 Cancelled %d task(s) (running: %d, pending: %d).\n", total, runningCount, pendingCount)
		}
	},
}

// runChatMode runs the interactive chat interface.
func runChatMode() {
	cwd := requireDaemon()
	cwdName := filepath.Base(cwd)

	// Welcome message
	fmt.Println()
	fmt.Println("🐏 Shepherd — Embedded Coding Agent")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Printf("📁 Working directory: %s\n", cwd)
	fmt.Println("Commands: exit, status, clear, help")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Println()

	// Configure readline
	rl, err := readline.NewEx(&readline.Config{
		Prompt:          fmt.Sprintf("\033[36m%s\033[0m 🐏 > ", cwdName),
		HistoryFile:     filepath.Join(config.GetConfigDir(), "history"),
		InterruptPrompt: "^C",
		EOFPrompt:       "exit",
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize readline: %v\n", err)
		return
	}
	defer rl.Close()

	client := apiclient.New()

	for {
		line, err := rl.Readline()
		if err != nil {
			if err == readline.ErrInterrupt {
				if len(line) == 0 {
					fmt.Println("\n👋 Goodbye!")
					break
				}
				continue
			}
			if err == io.EOF {
				fmt.Println("\n👋 Goodbye!")
				break
			}
			continue
		}

		input := strings.TrimSpace(line)
		if input == "" {
			continue
		}

		// Handle built-in commands
		switch strings.ToLower(input) {
		case "exit", "quit", "q":
			fmt.Println("👋 Goodbye!")
			return

		case "help", "?":
			printChatHelp()
			continue

		case "status":
			printStatus()
			continue

		case "clear", "cls":
			fmt.Print("\033[H\033[2J")
			continue
		}

		// Execute in the current directory via the daemon
		fmt.Println()
		if err := runEmbeddedStream(client, cwd, input); err != nil {
			fmt.Fprintf(os.Stderr, "\n❌ %v\n", err)
		}
		fmt.Println()
	}
}

// printChatHelp prints help message for chat mode.
func printChatHelp() {
	fmt.Println()
	fmt.Println("🐏 Shepherd — Embedded Coding Agent Help")
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Println()
	fmt.Println("💬 Request work in natural language. Each request runs in the current")
	fmt.Println("   directory via the shepherd daemon:")
	fmt.Println("   \"Add login feature\"")
	fmt.Println("   \"Fix the bug\"")
	fmt.Println("   \"Write tests\"")
	fmt.Println()
	fmt.Println("⌨️  Built-in commands:")
	fmt.Println("   status    - Show overall status")
	fmt.Println("   clear     - Clear screen")
	fmt.Println("   help      - Show this help")
	fmt.Println("   exit      - Quit")
	fmt.Println()
}

// printStatus prints the current status in chat mode.
func printStatus() {
	fmt.Println()

	// Sheep status
	sheepList, _ := worker.List()
	running := runningTasksBySheep()
	fmt.Println("🐏 Sheep status:")
	if len(sheepList) == 0 {
		fmt.Println("   (none)")
	} else {
		for _, s := range sheepList {
			status := worker.StatusToKorean(s.Status)
			label := providerModelLabel(string(s.Provider), s.Model)
			now := "-"
			if t := running[s.Name]; t != nil {
				now = currentTaskLabel(t)
			}
			fmt.Printf("   %-10s %-8s %-16s %s\n", s.Name, status, label, now)
		}
	}
	fmt.Println()

	// Project status
	projects, _ := project.List()
	projectSheep, _ := queue.ProjectSheepNames()
	fmt.Println("📁 Project status:")
	if len(projects) == 0 {
		fmt.Println("   (none)")
	} else {
		for _, p := range projects {
			def := providerModelLabel(p.DefaultProvider, p.DefaultModel)
			if def == "" {
				def = "-"
			}
			line := fmt.Sprintf("   %-15s %-25s %s", p.Name, fmt.Sprintf(i18n.T().CLIProjectDefaultsFmt, def), p.Path)
			if sh := projectSheep[p.ID]; sh != "" {
				line += fmt.Sprintf(" [%s]", sh)
			}
			fmt.Println(line)
		}
	}
	fmt.Println()

	// Task status
	counts, _ := queue.CountByStatus()
	fmt.Printf("📋 Tasks: pending %d, running %d, completed %d, failed %d\n",
		counts[task.StatusPending], counts[task.StatusRunning], counts[task.StatusCompleted], counts[task.StatusFailed])
	fmt.Println()
}

// bareTaskRef returns the task ID when the entire input is nothing but a task
// reference like "#5630" (optionally surrounded by whitespace). Unlike
// extractTaskID, it deliberately does NOT match prompts that merely contain a
// "#number" somewhere, so a legitimate single-task prompt is never mistaken for
// a status query.
func bareTaskRef(input string) int {
	re := regexp.MustCompile(`^\s*#(\d+)\s*$`)
	if matches := re.FindStringSubmatch(input); len(matches) > 1 {
		id, _ := strconv.Atoi(matches[1])
		return id
	}
	return 0
}

// printTaskDetail prints detailed information about a specific task.
func printTaskDetail(taskID int) {
	fmt.Println()
	task, err := queue.GetTask(taskID)
	if err != nil {
		fmt.Printf("❌ Task #%d not found\n", taskID)
		return
	}

	sheepName := "-"
	if task.Edges.Sheep != nil {
		sheepName = task.Edges.Sheep.Name
	}
	projectName := "-"
	if task.Edges.Project != nil {
		projectName = task.Edges.Project.Name
	}
	status := queue.StatusToKorean(task.Status)

	fmt.Printf("📋 Task #%d details\n", taskID)
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	fmt.Printf("Status: %s\n", status)
	fmt.Printf("Created: %s\n", task.CreatedAt.Format("2006-01-02 15:04:05"))
	if !task.StartedAt.IsZero() {
		fmt.Printf("Started: %s\n", task.StartedAt.Format("2006-01-02 15:04:05"))
	}
	if !task.CompletedAt.IsZero() {
		fmt.Printf("Completed: %s\n", task.CompletedAt.Format("2006-01-02 15:04:05"))
	}
	fmt.Printf("🐏 Sheep: %s\n", sheepName)
	fmt.Printf("📁 Project: %s\n", projectName)
	fmt.Println()
	fmt.Println("📝 Prompt:")
	fmt.Println(task.Prompt)
	fmt.Println()
	if task.Summary != "" {
		fmt.Println("✅ Result:")
		fmt.Println(task.Summary)
		fmt.Println()
	}
	if len(task.FilesModified) > 0 {
		fmt.Printf("📁 Modified files: %s\n", strings.Join(task.FilesModified, ", "))
	}
	changes := taskchanges.Build(context.Background(), task, false)
	if changes.Available {
		fmt.Printf("📸 Changes: %d files, +%d −%d (checkpoint)\n",
			len(changes.Files), changes.Additions, changes.Deletions)
		if len(changes.RepositoriesMissing) > 0 {
			fmt.Printf("⚠️  Repositories missing, changes not shown: %s\n",
				strings.Join(changes.RepositoriesMissing, ", "))
		}
	} else {
		fmt.Printf("📸 Changes: %s\n", changes.Reason)
	}
	if task.Error != "" {
		fmt.Println("❌ Error:")
		fmt.Println(task.Error)
	}
	fmt.Println()
}

// executeTask executes a task through the full workflow.
func executeTask(prompt string) {
	cwd := requireDaemon()

	fmt.Printf("🐏 Running in %s\n\n", cwd)

	client := apiclient.New()
	if err := runEmbeddedStream(client, cwd, prompt); err != nil {
		fmt.Fprintf(os.Stderr, "\n❌ %v\n", err)
		os.Exit(1)
	}
}

// runEmbeddedStream runs the embedded agent in projectPath through the daemon
// and streams its output to stdout. It is shared by single-shot and REPL
// execution. It returns an error when the run fails (connection or agent
// error); output events are printed as they arrive.
func runEmbeddedStream(client *apiclient.Client, projectPath, prompt string) error {
	var agentErr error
	err := client.RunEmbedded(context.Background(), projectPath, prompt, "", func(eventType string, data json.RawMessage) {
		switch eventType {
		case "output":
			var ev struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(data, &ev) == nil {
				fmt.Print(ev.Text)
			}
		case "done":
			var ev struct {
				Result           string   `json:"result"`
				FilesModified    []string `json:"files_modified"`
				CostUSD          float64  `json:"cost_usd"`
				Incomplete       bool     `json:"incomplete"`
				IncompleteReason string   `json:"incomplete_reason"`
			}
			if json.Unmarshal(data, &ev) == nil {
				printEmbeddedSummary(ev.Result, ev.FilesModified, ev.CostUSD, ev.Incomplete, ev.IncompleteReason)
			}
		case "error":
			var ev struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(data, &ev) == nil {
				agentErr = fmt.Errorf("%s", ev.Message)
			}
		}
	})
	if err != nil {
		return err
	}
	return agentErr
}

// printEmbeddedSummary prints the closing summary of an embedded run.
func printEmbeddedSummary(result string, filesModified []string, cost float64, incomplete bool, incompleteReason string) {
	fmt.Println()
	fmt.Println("━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━")
	if incomplete {
		fmt.Printf("⚠️  Incomplete: %s\n", incompleteReason)
	} else {
		fmt.Println("✅ Done")
	}
	if len(filesModified) > 0 {
		fmt.Printf("📁 Modified: %s\n", strings.Join(filesModified, ", "))
	}
	if cost > 0 {
		fmt.Printf("💰 Cost: $%.4f\n", cost)
	}
	if result != "" {
		fmt.Printf("📝 %s\n", truncate(result, 300))
	}
}

// requireDaemon returns the current working directory and exits with a clear
// message when the daemon is not running. The direct embedded path is served
// by the daemon, which owns the provider/MCP/queue wiring.
func requireDaemon() string {
	if !daemon.IsRunning() {
		fmt.Fprintln(os.Stderr, "❌ shepherd daemon is not running.")
		fmt.Fprintln(os.Stderr, "   Start it with: shepherd serve")
		os.Exit(1)
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to get working directory: %v\n", err)
		os.Exit(1)
	}
	return cwd
}

// truncate truncates a string to maxLen characters.
func truncate(s string, maxLen int) string {
	// Remove newlines and use only the first line
	lines := strings.Split(s, "\n")
	s = lines[0]
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

// status command
var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show overall status",
	Long:  "Displays the overall status of sheep, projects, and tasks.",
	Run: func(cmd *cobra.Command, args []string) {
		// Sheep status
		sheepList, err := worker.List()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list sheep: %v\n", err)
			os.Exit(1)
		}
		running := runningTasksBySheep()

		fmt.Println("=== 🐏 Sheep Status ===")
		if len(sheepList) == 0 {
			fmt.Println("  (none)")
		} else {
			for _, s := range sheepList {
				status := worker.StatusToKorean(s.Status)
				label := providerModelLabel(string(s.Provider), s.Model)
				now := "-"
				if t := running[s.Name]; t != nil {
					now = currentTaskLabel(t)
				}
				fmt.Printf("  %-10s %-8s %-16s %s\n", s.Name, status, label, now)
			}
		}
		fmt.Println()

		// Project status
		projects, err := project.List()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list projects: %v\n", err)
			os.Exit(1)
		}
		projectSheep, _ := queue.ProjectSheepNames()

		fmt.Println("=== 📁 Project Status ===")
		if len(projects) == 0 {
			fmt.Println("  (none)")
		} else {
			for _, p := range projects {
				def := providerModelLabel(p.DefaultProvider, p.DefaultModel)
				if def == "" {
					def = "-"
				}
				line := fmt.Sprintf("  %-15s %-25s %s", p.Name, fmt.Sprintf(i18n.T().CLIProjectDefaultsFmt, def), p.Path)
				if sh := projectSheep[p.ID]; sh != "" {
					line += fmt.Sprintf(" [%s]", sh)
				}
				fmt.Println(line)
			}
		}
		fmt.Println()

		// Task status
		counts, err := queue.CountByStatus()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to get task status: %v\n", err)
			os.Exit(1)
		}

		fmt.Println("=== 📋 Task Status ===")
		fmt.Printf("  Pending: %d, Running: %d, Completed: %d, Failed: %d\n",
			counts[task.StatusPending], counts[task.StatusRunning], counts[task.StatusCompleted], counts[task.StatusFailed])

		// Recent 5 tasks
		tasks, err := queue.ListTasks(5)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to list tasks: %v\n", err)
			os.Exit(1)
		}

		if len(tasks) > 0 {
			labels := sheepLabelsByName()
			fmt.Println("\n  Recent tasks:")
			for _, t := range tasks {
				sheepName := "-"
				if t.Edges.Sheep != nil {
					sheepName = t.Edges.Sheep.Name
					if l := labels[sheepName]; l != "" {
						sheepName += "[" + l + "]"
					}
				}
				status := queue.StatusToKorean(t.Status)
				prompt := truncate(t.Prompt, 30)
				fmt.Printf("    #%-4d %-10s %-6s %s\n", t.ID, sheepName, status, prompt)
			}
		}
	},
}

// log command
var logLimit int

var logCmd = &cobra.Command{
	Use:   "log [sheep]",
	Short: "Task log",
	Long:  "Displays task logs per sheep. Shows all logs if no sheep name is specified.",
	Run: func(cmd *cobra.Command, args []string) {
		var tasks []*ent.Task
		var err error
		labels := sheepLabelsByName()
		running := runningTasksBySheep()

		if len(args) > 0 {
			// Logs for a specific sheep
			sheepName := args[0]
			tasks, err = queue.ListTasksBySheep(sheepName)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to fetch logs: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("=== 🐏 %s Task Log ===\n", sheepName)
			if sh, err := worker.Get(sheepName); err == nil {
				label := providerModelLabel(string(sh.Provider), sh.Model)
				fmt.Printf(i18n.T().CLILogProviderStatusFmt, label, worker.StatusToKorean(sh.Status))
				if t := running[sheepName]; t != nil {
					fmt.Printf(i18n.T().CLILogNowFmt, currentTaskLabel(t))
				} else {
					fmt.Print(i18n.T().CLILogNowNone)
				}
			}
		} else {
			// All logs
			tasks, err = queue.ListTasks(logLimit)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to fetch logs: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("=== 📋 All Task Logs ===")
			if sheepList, err := worker.List(); err == nil {
				for _, s := range sheepList {
					line := fmt.Sprintf("  %s [%s] %s", s.Name, providerModelLabel(string(s.Provider), s.Model), worker.StatusToKorean(s.Status))
					if t := running[s.Name]; t != nil {
						line += " " + currentTaskLabel(t)
					}
					fmt.Println(line)
				}
			}
		}

		if len(tasks) == 0 {
			fmt.Println("  No task history.")
			return
		}

		for _, t := range tasks {
			sheepName := "-"
			if t.Edges.Sheep != nil {
				sheepName = t.Edges.Sheep.Name
				if l := labels[sheepName]; l != "" {
					sheepName += "[" + l + "]"
				}
			}
			projectName := "-"
			if t.Edges.Project != nil {
				projectName = t.Edges.Project.Name
			}
			status := queue.StatusToKorean(t.Status)
			timeStr := t.CreatedAt.Format("01/02 15:04")

			fmt.Printf("\n#%d [%s] %s\n", t.ID, status, timeStr)
			fmt.Printf("  Sheep: %s, Project: %s\n", sheepName, projectName)
			fmt.Printf("  Prompt: %s\n", truncate(t.Prompt, 50))

			if t.Summary != "" {
				fmt.Printf("  Result: %s\n", truncate(t.Summary, 50))
			}
			if len(t.FilesModified) > 0 {
				fmt.Printf("  Modified: %s\n", strings.Join(t.FilesModified, ", "))
			}
			if t.Error != "" {
				fmt.Printf("  Error: %s\n", truncate(t.Error, 50))
			}
		}
	},
}

// history command
var historyCmd = &cobra.Command{
	Use:   "history <project>",
	Short: "Project history",
	Long:  "Displays the task history for a specific project.",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]

		// Check project exists
		proj, err := project.Get(projectName)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to find project: %v\n", err)
			os.Exit(1)
		}

		tasks, err := queue.ListTasksByProject(projectName)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to fetch history: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("=== 📁 %s History ===\n", proj.Name)
		fmt.Printf("Path: %s\n", proj.Path)
		if proj.Description != "" {
			fmt.Printf("Description: %s\n", proj.Description)
		}
		def := providerModelLabel(proj.DefaultProvider, proj.DefaultModel)
		if def == "" {
			def = "-"
		}
		fmt.Printf("%s\n", fmt.Sprintf(i18n.T().CLIProjectDefaultsFmt, def))
		labels := sheepLabelsByName()
		if projectSheep, err := queue.ProjectSheepNames(); err == nil {
			if sh := projectSheep[proj.ID]; sh != "" {
				fmt.Printf(i18n.T().CLIHistorySheepFmt, sh, labels[sh])
			}
		}
		if t, sh := runningTaskForProject(proj.Name); t != nil {
			fmt.Printf(i18n.T().CLIHistoryNowFmt, sh, currentTaskLabel(t))
		}
		fmt.Println()

		if len(tasks) == 0 {
			fmt.Println("No task history.")
			return
		}

		// Statistics
		var completed, failed int
		for _, t := range tasks {
			switch t.Status {
			case "completed":
				completed++
			case "failed":
				failed++
			}
		}
		fmt.Printf("Total: %d (completed: %d, failed: %d)\n\n", len(tasks), completed, failed)

		// Task list
		for _, t := range tasks {
			sheepName := "-"
			if t.Edges.Sheep != nil {
				sheepName = t.Edges.Sheep.Name
				if l := labels[sheepName]; l != "" {
					sheepName += "[" + l + "]"
				}
			}
			status := queue.StatusToKorean(t.Status)
			timeStr := t.CreatedAt.Format("01/02 15:04")

			fmt.Printf("#%d [%s] %s - %s\n", t.ID, status, timeStr, sheepName)
			fmt.Printf("   %s\n", truncate(t.Prompt, 60))
			if t.Summary != "" {
				fmt.Printf("   → %s\n", truncate(t.Summary, 60))
			}
		}
	},
}

// mcp command
var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Run MCP server",
	Long: `Runs the MCP (Model Context Protocol) server.
Claude Code can communicate with shepherd through this server.

Configuration example (~/.claude/claude_desktop_config.json):
{
  "mcpServers": {
    "shepherd": {
      "command": "shepherd",
      "args": ["mcp"]
    }
  }
}`,
	Run: func(cmd *cobra.Command, args []string) {
		// Initialize for MCP
		if err := mcp.InitForTools(); err != nil {
			fmt.Fprintf(os.Stderr, "Initialization failed: %v\n", err)
			os.Exit(1)
		}
		defer db.Close()

		minimal, _ := cmd.Flags().GetBool("minimal")

		// Stateless client mode: browser tools and DB-write tools (wiki_create/
		// wiki_edit, issue_upsert/issue_execute) forward to the long-running
		// shepherd daemon over a loopback HTTP endpoint — chrome sessions
		// survive across mcp child invocations, and sandboxed hosts that
		// cannot write ~/.shepherd still succeed (task #7865).
		server := mcp.NewClient(minimal)
		if err := server.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "MCP server error: %v\n", err)
			os.Exit(1)
		}
	},
}

// browser command group
var browserCmd = &cobra.Command{
	Use:   "browser",
	Short: "Browser automation",
	Long:  "Control a browser to open web pages, extract content, or interact with them.",
}

var browserSheepName string
var browserPageName string
var browserHeadless bool
var browserSelector string

var browserOpenCmd = &cobra.Command{
	Use:   "open <url>",
	Short: "Open a URL",
	Long:  "Starts a browser session and opens the URL.",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		url := args[0]
		sheepName := browserSheepName
		if sheepName == "" {
			sheepName = names.ManagerName
		}

		mgr := browser.GetManager()
		sess, err := mgr.GetOrCreateSession(sheepName, &browser.SessionOptions{
			Headless: browserHeadless,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create browser session: %v\n", err)
			os.Exit(1)
		}

		page, err := sess.OpenPage(url, browserPageName)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to open page: %v\n", err)
			os.Exit(1)
		}

		info, _ := page.Info()
		fmt.Printf("🌐 Page opened: %s\n", info.Title)
		fmt.Printf("   URL: %s\n", info.URL)
	},
}

var browserGetHTMLCmd = &cobra.Command{
	Use:   "get-html",
	Short: "Get HTML",
	Long:  "Gets the HTML of the current page or a specific element.",
	Run: func(cmd *cobra.Command, args []string) {
		sheepName := browserSheepName
		if sheepName == "" {
			sheepName = names.ManagerName
		}

		mgr := browser.GetManager()
		sess := mgr.GetSession(sheepName)
		if sess == nil {
			fmt.Fprintf(os.Stderr, "No session found. Open a page first with 'browser open <url>'.\n")
			os.Exit(1)
		}

		html, err := browser.GetHTML(sess, browserPageName, browserSelector)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to get HTML: %v\n", err)
			os.Exit(1)
		}

		fmt.Println(html)
	},
}

var browserGetTextCmd = &cobra.Command{
	Use:   "get-text <selector>",
	Short: "Get text",
	Long:  "Gets the text content of a specific element.",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		selector := args[0]
		sheepName := browserSheepName
		if sheepName == "" {
			sheepName = names.ManagerName
		}

		mgr := browser.GetManager()
		sess := mgr.GetSession(sheepName)
		if sess == nil {
			fmt.Fprintf(os.Stderr, "No session found. Open a page first with 'browser open <url>'.\n")
			os.Exit(1)
		}

		text, err := browser.GetText(sess, browserPageName, selector)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to get text: %v\n", err)
			os.Exit(1)
		}

		fmt.Println(text)
	},
}

var browserCloseCmd = &cobra.Command{
	Use:   "close",
	Short: "Close browser session",
	Long:  "Closes the browser session.",
	Run: func(cmd *cobra.Command, args []string) {
		sheepName := browserSheepName
		if sheepName == "" {
			sheepName = names.ManagerName
		}

		mgr := browser.GetManager()
		if err := mgr.CloseSession(sheepName); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to close session: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("🌐 Browser session closed (%s)\n", sheepName)
	},
}

var browserListCmd = &cobra.Command{
	Use:   "list",
	Short: "List open pages",
	Long:  "Displays a list of currently open pages.",
	Run: func(cmd *cobra.Command, args []string) {
		sheepName := browserSheepName
		if sheepName == "" {
			sheepName = names.ManagerName
		}

		mgr := browser.GetManager()
		sess := mgr.GetSession(sheepName)
		if sess == nil {
			fmt.Println("No open sessions.")
			return
		}

		pages := sess.ListPages()
		if len(pages) == 0 {
			fmt.Println("No open pages.")
			return
		}

		fmt.Printf("Open pages (%d):\n", len(pages))
		for _, p := range pages {
			defaultMark := ""
			if p.IsDefault {
				defaultMark = " (default)"
			}
			fmt.Printf("  🌐 %s%s\n", p.Name, defaultMark)
			fmt.Printf("     %s\n", p.URL)
		}
	},
}

// browserStatusCmd shows the status of all active browser sessions.
var browserStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show browser session status",
	Long:  "Displays the status of all active browser sessions across all sheep.",
	Run: func(cmd *cobra.Command, args []string) {
		info, err := daemon.ReadRuntime()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Shepherd daemon is not running: %v\n", err)
			os.Exit(1)
		}

		body, _ := json.Marshal(map[string]interface{}{
			"tool": "browser_list_sessions",
			"args": map[string]interface{}{},
		})

		req, err := http.NewRequest(http.MethodPost, info.Addr+"/api/_internal/mcp/call", bytes.NewReader(body))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create request: %v\n", err)
			os.Exit(1)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-MCP-Token", info.MCPToken)

		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Daemon unreachable at %s: %v\n", info.Addr, err)
			os.Exit(1)
		}
		defer resp.Body.Close()

		raw, _ := io.ReadAll(resp.Body)
		var envelope struct {
			Success bool        `json:"success"`
			Data    interface{} `json:"data"`
			Error   string      `json:"error"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid daemon response: %s\n", string(raw))
			os.Exit(1)
		}
		if !envelope.Success {
			fmt.Fprintf(os.Stderr, "Daemon error: %s\n", envelope.Error)
			os.Exit(1)
		}
		if dataStr, ok := envelope.Data.(string); ok {
			fmt.Println(dataStr)
			return
		}
		fmt.Println("Unexpected data type from daemon")
	},
}

var browserScreenshotCmd = &cobra.Command{
	Use:   "screenshot [path]",
	Short: "Capture screenshot",
	Long:  "Captures a screenshot of the current page.",
	Args:  cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		sheepName := browserSheepName
		if sheepName == "" {
			sheepName = names.ManagerName
		}

		path := ""
		if len(args) > 0 {
			path = args[0]
		}

		mgr := browser.GetManager()
		sess := mgr.GetSession(sheepName)
		if sess == nil {
			fmt.Fprintf(os.Stderr, "No session found. Open a page first with 'browser open <url>'.\n")
			os.Exit(1)
		}

		data, err := browser.Screenshot(sess, browserPageName, browserSelector, path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to capture screenshot: %v\n", err)
			os.Exit(1)
		}

		if path != "" {
			fmt.Printf("📸 Screenshot saved: %s (%d bytes)\n", path, len(data))
		} else {
			fmt.Printf("📸 Screenshot captured (%d bytes)\n", len(data))
		}
	},
}

var browserFetchCmd = &cobra.Command{
	Use:   "fetch <url>",
	Short: "Open URL and fetch content",
	Long:  "Opens a URL and fetches the rendered HTML or text. The session is closed automatically.",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		url := args[0]
		sheepName := browserSheepName
		if sheepName == "" {
			sheepName = names.ManagerName
		}

		mgr := browser.GetManager()
		sess, err := mgr.GetOrCreateSession(sheepName, &browser.SessionOptions{
			Headless: browserHeadless,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create browser session: %v\n", err)
			os.Exit(1)
		}
		defer mgr.CloseSession(sheepName)

		_, err = sess.OpenPage(url, "")
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to open page: %v\n", err)
			os.Exit(1)
		}

		if browserSelector != "" {
			// Get text of a specific element
			text, err := browser.GetText(sess, "", browserSelector)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to get text: %v\n", err)
				os.Exit(1)
			}
			fmt.Println(text)
		} else {
			// Get full HTML
			html, err := browser.GetHTML(sess, "", "")
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to get HTML: %v\n", err)
				os.Exit(1)
			}
			fmt.Println(html)
		}
	},
}

// tui command
// serve command
var serveDaemon bool
var serveCORSOrigin string

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the Shepherd daemon server",
	Long: `Starts the Shepherd daemon with REST API server.
The daemon runs the task queue processor and serves the API.

Use --daemon / -d to run in background.`,
	Run: func(cmd *cobra.Command, args []string) {
		// Check if already running
		if daemon.IsRunning() {
			pid, _ := daemon.ReadPID()
			fmt.Printf("⚠️  Shepherd daemon is already running (PID: %d)\n", pid)
			os.Exit(1)
		}

		// Background mode: re-exec with serve-foreground hidden command
		if serveDaemon {
			child, err := startDaemonProcess(nil)
			if err != nil {
				fmt.Fprintf(os.Stderr, "❌ Failed to start daemon: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("🐑 Shepherd daemon started (PID: %d, log: %s)\n", child.Process.Pid, daemonLogPath())
			return
		}

		// Foreground mode (when called without -d)
		runServeForeground()
	},
}

// startDaemonProcess re-executes this binary as a detached daemon. prepare, when
// given, can change the command before it starts.
func startDaemonProcess(prepare func(*exec.Cmd)) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	child := exec.Command(exe, "serve-foreground")
	// Redirect daemon stdout/stderr to a log file. Previously these
	// were nil, so the daemon's output (including the "server error"
	// and panic messages from runServeForeground) went nowhere and a
	// dead daemon left no trace (windows_tool_bugs B4). Append mode
	// keeps history across restarts.
	if logFile, logErr := openDaemonLogFile(); logErr == nil {
		defer logFile.Close()
		child.Stdout = logFile
		child.Stderr = logFile
	} else {
		fmt.Fprintf(os.Stderr, "⚠️  Cannot open daemon log file (%v); daemon output will be lost\n", logErr)
	}
	detachProcess(child)
	envutil.SetCleanEnv(child)
	// Forward --cors-origin flag as env var to daemon process
	if serveCORSOrigin != "" {
		child.Env = append(child.Env, "SHEPHERD_CORS_ORIGIN="+serveCORSOrigin)
	}
	if prepare != nil {
		prepare(child)
	}
	return child, child.Start()
}

var serveForegroundCmd = &cobra.Command{
	Use:    "serve-foreground",
	Hidden: true,
	Run: func(cmd *cobra.Command, args []string) {
		runServeForeground()
	},
}

// daemonLogPath returns the log file the background daemon writes to.
// Lives next to the other daemon state files (PID, runtime.json) under the
// config dir so `shepherd serve -d` can tell the user exactly where to look
// when the daemon dies silently.
func daemonLogPath() string {
	return filepath.Join(config.GetConfigDir(), "logs", "daemon.log")
}

// openDaemonLogFile opens (creating if needed) the daemon log file in append
// mode. The parent process keeps the handle only until child.Start; the child
// inherits the file descriptor as its stdout/stderr.
func openDaemonLogFile() (*os.File, error) {
	path := daemonLogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
}

func runServeForeground() {
	// Refuse to start if a live daemon already owns the PID. This guard must
	// live here — not only in the `serve` wrapper — because recovery below
	// rewrites the running state of tasks and sheep. A redundant
	// `serve-foreground` launch (direct call, supervisor restart race, racing
	// `serve -d`) would otherwise mark the real daemon's live work as
	// interrupted and only then fail to bind the port. A stale PID (previous
	// daemon dead) makes IsRunning() false, so legitimate restarts still
	// recover normally.
	if daemon.IsRunning() {
		pid, _ := daemon.ReadPID()
		fmt.Printf("⚠️  Shepherd daemon is already running (PID: %d); refusing to start a second instance.\n", pid)
		os.Exit(1)
	}

	// Recover stuck tasks/sheep — the daemon is the legitimate task owner.
	//
	// The shepherd wake hook (#597) is registered BEFORE recovery on purpose:
	// if the previous daemon died mid-task, those recovered failures are exactly
	// what the 목자 should hear about on startup. CLI entry points never reach
	// this line, so their bulk-cancel paths stay silent. wakeProcessor is wired
	// to the real processor below once it exists; until then a wake falls back
	// to the processor's 2s poll tick.
	manager.RegisterHooks(nil)

	recoverFromAbnormalTermination(true)

	// Check auth setup
	if config.GetString("auth_username") == "" {
		fmt.Println("⚠️  Authentication not configured. Run 'shepherd auth setup' first.")
		fmt.Println("   API will accept all requests without authentication.")
	}

	// Ensure JWT secret exists — auto-generate if missing
	if config.GetString("auth_jwt_secret") == "" {
		secretBytes := make([]byte, 32)
		if _, err := cryptoRand.Read(secretBytes); err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to generate JWT secret: %v\n", err)
			os.Exit(1)
		}
		jwtSecret := fmt.Sprintf("%x", secretBytes)
		config.Set("auth_jwt_secret", jwtSecret)
		fmt.Println("🔑 JWT secret auto-generated and saved to config")
	}

	// Register wiki auto-ingest LLM callback (uses manager sheep for LLM calls)
	wiki.SetLLMCallback(func(promptText string) (string, error) {
		_, managerErr := worker.GetOrCreateManager()
		if managerErr != nil {
			return "", fmt.Errorf("manager sheep not available: %w", managerErr)
		}
		opts := worker.DefaultInteractiveOptions(
			func(string) {},
			nil,
		)
		opts.Timeout = 10 * time.Minute
		res, err := worker.ExecuteInteractive(names.ManagerName, promptText, opts)
		if err != nil {
			return "", err
		}
		return res.Result, nil
	})

	// Snapshot the models OpenCode reports (`opencode models`) once at daemon
	// startup. The Settings selector uses this list instead of parsing
	// OpenCode's config.json, so it matches what `opencode run -m` accepts.
	config.InitOpenCodeModelList()

	// Same for grok: `grok models` reports the models the logged-in account can
	// actually select, and that set changes with the CLI version. The Grok
	// Settings selector reads this cache (with an explicit refresh button).
	config.InitGrokModelList()

	// Claude, and Codex and Antigravity when they are set up, in the background.
	config.InitCLIModelLists()

	// Cache git origin URLs for projects registered before repo_url existed, in
	// the background: /api/projects only reads the cached column, so it must not
	// spawn `git` per project on every request.
	go func() {
		if n, err := project.BackfillRepoURLs(); err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Failed to backfill repo URLs: %v\n", err)
		} else if n > 0 {
			fmt.Printf("🔗 Cached repository URLs for %d projects\n", n)
		}
	}()

	// Start queue processor
	processor := queue.NewProcessor(2 * time.Second)
	processor.Start()
	defer processor.Stop()

	// Point the shepherd wake path (#597) at the real processor so a freshly
	// enqueued review task starts immediately instead of waiting for the next
	// 2s tick. The hook itself was registered before startup recovery above.
	manager.RegisterHooks(processor)

	// Start scheduler (checks schedules every 1 minute)
	sched := scheduler.New(1 * time.Minute)
	sched.Start()
	defer sched.Stop()

	// Start the shepherd patrol loop (#600): every shepherd_patrol_interval
	// the code re-checks the management scope and wakes the 목자 only for
	// findings that are new since the previous pass. The loop beats once a
	// minute and re-reads the setting each beat, so changes apply from the
	// next tick; interval "0" leaves it idle.
	patrol := manager.NewPatrol()
	patrol.Start()
	defer patrol.Stop()

	// Prune task checkpoint refs once after startup, then daily. The goroutine
	// stops when the daemon shuts down.
	checkpointPruneStop := make(chan struct{})
	defer close(checkpointPruneStop)
	go queue.StartCheckpointPruner(checkpointPruneStop)

	// Clean finished thread worktrees and branches once after startup, then
	// daily (same schedule as the checkpoint pruner).
	go queue.StartWorktreePruner(checkpointPruneStop)

	// Seed bundled skills
	if err := skill.SeedBundledSkills(); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Failed to seed bundled skills: %v\n", err)
	}

	// Check CORS origin configuration
	corsOrigin := serveCORSOrigin
	if corsOrigin == "" {
		corsOrigin = os.Getenv("SHEPHERD_CORS_ORIGIN")
	}
	if corsOrigin == "" || corsOrigin == "*" {
		fmt.Println("⚠️  CORS origin not configured. Set SHEPHERD_CORS_ORIGIN or use --cors-origin for production use.")
	}

	// Create and start server with embedded web UI
	server.Version = version
	srv := server.New(processor, sched, server.WebDistFS(), serveCORSOrigin)
	srv.WireProcessorCallbacks()
	srv.WireThreadEventCallbacks()
	srv.WireSchedulerCallbacks()

	// Shepherd user-confirmation requests (#601): a new request or a decision
	// broadcasts an SSE event so the open needs-attention panel refreshes its
	// "목자 요청" list without a poll. The cost-limit hook fires the first time
	// today's combined spend crosses shepherd_daily_cost_limit_usd, so the
	// status card flips to the over-cap state right away too.
	manager.RegisterRequestNotifyHook(func(rec *manager.ShepherdRequestRecord, event string) {
		srv.Hub().Broadcast(server.SSEEvent{Type: event, Data: map[string]interface{}{
			"id":         rec.ID,
			"kind":       rec.Kind,
			"status":     rec.Status,
			"project":    rec.ProjectName,
			"target_id":  rec.TargetID,
			"reason":     rec.Reason,
			"sheep_name": rec.RequesterSheep,
			"task_id":    rec.RequestedByTask,
		}})
	})
	defer manager.RegisterRequestNotifyHook(nil)
	manager.RegisterCostLimitHook(func(spent, limit float64) {
		srv.Hub().Broadcast(server.SSEEvent{Type: "shepherd_cost_limit", Data: map[string]interface{}{
			"spent_usd": spent,
			"limit_usd": limit,
		}})
	})
	defer manager.RegisterCostLimitHook(nil)

	// Write PID
	if err := daemon.WritePID(); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Failed to write PID file: %v\n", err)
	}
	defer daemon.RemovePID()

	addr := fmt.Sprintf("%s:%d", config.GetString("server_host"), config.GetInt("server_port"))

	// Write runtime info — endpoint + ephemeral mcp token — so stateless
	// `shepherd mcp` children can forward browser tool calls back to this
	// daemon (where chrome sessions actually live). Loopback URL: callers
	// always reach the daemon via 127.0.0.1 even when bound to 0.0.0.0.
	loopbackURL := fmt.Sprintf("http://127.0.0.1:%d", config.GetInt("server_port"))
	if rtInfo, err := daemon.WriteRuntime(loopbackURL); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Failed to write runtime info: %v\n", err)
	} else {
		srv.SetMCPToken(rtInfo.MCPToken)
	}
	defer daemon.RemoveRuntime()

	fmt.Printf("🐑 Shepherd daemon starting on %s\n", addr)

	// Optional reasoning-injection proxy. Routes opencode → llama-server with
	// chat_template_kwargs.enable_thinking=true added to outgoing chat
	// completions, since opencode's @ai-sdk adapter strips that field.
	proxyCtx, proxyCancel := context.WithCancel(context.Background())
	defer proxyCancel()
	if config.GetBool("opencode_thinking_proxy_enabled") {
		port := config.GetInt("opencode_thinking_proxy_port")
		target := config.GetString("opencode_thinking_proxy_target")
		if target == "" {
			fmt.Fprintln(os.Stderr, "⚠️  opencode_thinking_proxy_enabled=true but opencode_thinking_proxy_target is empty; proxy disabled")
		} else {
			go func() {
				if err := llmproxy.Run(proxyCtx, port, target); err != nil {
					fmt.Fprintf(os.Stderr, "⚠️  Thinking proxy stopped: %v\n", err)
				}
			}()
		}
	}

	// Start server in goroutine. Listen errors (and panics) are funnelled
	// through listenErr so the main thread can shut down cleanly instead of
	// hard os.Exit from a child goroutine (which skipped processor/sheep
	// cleanup and looked like "daemon died" mid-task).
	listenErr := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				listenErr <- fmt.Errorf("server panic: %v", r)
			}
		}()
		if err := srv.Listen(addr); err != nil {
			listenErr <- err
			return
		}
		listenErr <- nil
	}()

	// Wait for signal or unexpected Listen failure.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, shutdownSignals()...)
	var sig os.Signal
	select {
	case sig = <-sigCh:
		fmt.Printf("\n🛑 Signal received (%v), shutting down...\n", sig)
	case err := <-listenErr:
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Server error (graceful shutdown): %v\n", err)
		} else {
			fmt.Println("\n🛑 HTTP server stopped, shutting down...")
		}
	}

	// Cleanup — kill child processes first so they don't outlive the daemon
	// as orphans (long OpenCode runs survive their parent), then reconcile DB.
	if killed := worker.CancelAllRunningTasks(); killed > 0 {
		fmt.Printf(i18n.T().CLITaskProcessKilledFmt, killed)
	}
	sheepCount, _ := worker.RecoverStuckSheep()
	if sheepCount > 0 {
		fmt.Printf("🐏 %d sheep status recovered\n", sheepCount)
	}
	taskCount, _ := queue.RecoverStuckTasks()
	if taskCount > 0 {
		fmt.Printf("📋 %d tasks interrupted\n", taskCount)
	}

	srv.Shutdown()
	db.Close()

	// os.Exit skips deferred calls, so run the state-file cleanup explicitly
	// here. RemoveRuntime in particular is how `shepherd stop` (and external
	// observers) detect that the graceful path actually ran — the HTTP
	// shutdown endpoint resolves through runtime.json, so leaving it behind
	// after a graceful stop would look identical to a hard-killed daemon.
	daemon.RemovePID()
	daemon.RemoveRuntime()
	os.Exit(0)
}

var serveStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the running Shepherd daemon",
	Run: func(cmd *cobra.Command, args []string) {
		if !daemon.IsRunning() {
			fmt.Println("ℹ️  Shepherd daemon is not running")
			return
		}
		if err := daemon.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "❌ %v\n", err)
			os.Exit(1)
		}
		fmt.Println("🛑 Shepherd daemon stopped")
	},
}

var serveStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Check Shepherd daemon status",
	Run: func(cmd *cobra.Command, args []string) {
		pid, running := daemon.GetStatus()
		if running {
			fmt.Printf("🟢 Shepherd daemon is running (PID: %d)\n", pid)
		} else {
			fmt.Println("🔴 Shepherd daemon is not running")
		}
	},
}

// auth command
var authCmd = &cobra.Command{
	Use:   "auth",
	Short: "Manage authentication",
}

var authSetupCmd = &cobra.Command{
	Use:   "setup",
	Short: "Setup authentication credentials",
	Run: func(cmd *cobra.Command, args []string) {
		reader := readline.NewCancelableStdin(os.Stdin)
		defer reader.Close()

		// Username
		fmt.Print("Username (default: admin): ")
		var username string
		fmt.Scanln(&username)
		if username == "" {
			username = "admin"
		}

		// Password (with echo disabled)
		fmt.Print("Password: ")
		passwordBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to read password: %v\n", err)
			os.Exit(1)
		}
		password := string(passwordBytes)

		// Confirm password
		fmt.Print("Confirm password: ")
		confirmBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to read password: %v\n", err)
			os.Exit(1)
		}

		if password != string(confirmBytes) {
			fmt.Fprintln(os.Stderr, "❌ Passwords do not match")
			os.Exit(1)
		}

		// Generate bcrypt hash
		hash, err := server.HashPassword(password)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to hash password: %v\n", err)
			os.Exit(1)
		}

		// Generate JWT secret if not set
		jwtSecret := config.GetString("auth_jwt_secret")
		if jwtSecret == "" {
			secretBytes := make([]byte, 32)
			if _, err := cryptoRand.Read(secretBytes); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Failed to generate JWT secret: %v\n", err)
				os.Exit(1)
			}
			jwtSecret = fmt.Sprintf("%x", secretBytes)
		}

		// Save config
		config.Set("auth_username", username)
		config.Set("auth_password_hash", hash)
		config.Set("auth_jwt_secret", jwtSecret)

		fmt.Println("✅ Authentication configured successfully")
		fmt.Printf("   Username: %s\n", username)
	},
}

var authChangePasswordCmd = &cobra.Command{
	Use:   "change-password",
	Short: "Change authentication password",
	Run: func(cmd *cobra.Command, args []string) {
		storedHash := config.GetString("auth_password_hash")
		if storedHash == "" {
			fmt.Fprintln(os.Stderr, "❌ No password configured. Run 'shepherd auth setup' first")
			os.Exit(1)
		}

		// Current password
		fmt.Print("Current password: ")
		currentBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to read password: %v\n", err)
			os.Exit(1)
		}

		if err := server.ComparePassword(storedHash, string(currentBytes)); err != nil {
			fmt.Fprintln(os.Stderr, "❌ Current password is incorrect")
			os.Exit(1)
		}

		// New password
		fmt.Print("New password: ")
		newBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to read password: %v\n", err)
			os.Exit(1)
		}

		fmt.Print("Confirm new password: ")
		confirmBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to read password: %v\n", err)
			os.Exit(1)
		}

		if string(newBytes) != string(confirmBytes) {
			fmt.Fprintln(os.Stderr, "❌ Passwords do not match")
			os.Exit(1)
		}

		hash, err := server.HashPassword(string(newBytes))
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to hash password: %v\n", err)
			os.Exit(1)
		}

		config.Set("auth_password_hash", hash)
		fmt.Println("✅ Password changed successfully")
	},
}

// recover command
var recoverCmd = &cobra.Command{
	Use:   "recover",
	Short: i18n.T().CLIRecoverShort,
	Long:  i18n.T().CLIRecoverLong,
	Run: func(cmd *cobra.Command, args []string) {
		// A live daemon owns the running tasks/sheep; recovering from a
		// separate process would corrupt its state. Defer to the daemon.
		if daemon.IsRunning() {
			pid, _ := daemon.ReadPID()
			fmt.Printf("⚠️  Shepherd daemon is running (PID: %d); recovery is handled by the daemon. Stop it first if you really need a manual recover.\n", pid)
			return
		}

		sheepCount, err := worker.RecoverStuckSheep()
		if err != nil {
			fmt.Fprintf(os.Stderr, i18n.T().CLISheepRecoverFailFmt, err)
			os.Exit(1)
		}

		taskCount, err := queue.RecoverStuckTasks()
		if err != nil {
			fmt.Fprintf(os.Stderr, i18n.T().CLITaskRecoverFailFmt, err)
			os.Exit(1)
		}

		if sheepCount == 0 && taskCount == 0 {
			fmt.Println(i18n.T().CLINothingToRecover)
		} else {
			if sheepCount > 0 {
				fmt.Printf(i18n.T().CLISheepRecoveredFmt, sheepCount)
			}
			if taskCount > 0 {
				fmt.Printf(i18n.T().CLITaskRecoveredFmt, taskCount)
			}
		}
	},
}

// init command (shepherd init)
var initCmd = &cobra.Command{
	Use:   "init [name]",
	Short: i18n.T().CLIInitShort,
	Long:  i18n.T().CLIInitLong,
	Args:  cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(os.Stderr, i18n.T().CLIGetCwdFailFmt, err)
			os.Exit(1)
		}

		projectName := filepath.Base(cwd)
		if len(args) > 0 {
			projectName = args[0]
		}

		res := project.AddWithResult(projectName, cwd, "")
		if res.Project != nil {
			fmt.Printf(i18n.T().CLIProjectRegisteredFmt, projectName, cwd)
			printNoSheepGuideIfNeeded()
		} else {
			errMsg := ""
			if res.Err != nil {
				errMsg = res.Err.Error()
			}
			if !strings.Contains(errMsg, "already exists") {
				fmt.Fprintf(os.Stderr, i18n.T().CLIProjectAddFailFmt, res.Err)
				os.Exit(1)
			}
			fmt.Printf(i18n.T().CLIProjectAlreadyFmt, projectName)
		}

		fmt.Println()
		fmt.Println(i18n.T().CLIInitReady)
		fmt.Println(i18n.T().CLIInitExample)
	},
}

// --- spec commands ---

var specGenType string
var specGenName string
var specGenProject string
var specListProject string

var specCmd = &cobra.Command{
	Use:   "spec",
	Short: "Manage spec documents",
	Long:  "Generate and manage spec template documents.",
}

var specGenerateCmd = &cobra.Command{
	Use:   "generate",
	Short: "Generate a spec template",
	Long:  "Generate a spec template file in the project's spec/ directory.\nTypes: overview, api, db-schema, db-erd, screen, flow, requirements, infra, env",
	Run: func(cmd *cobra.Command, args []string) {
		projectPath, err := resolveProjectPath(specGenProject)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		title := specGenName
		if title == "" {
			title = "Untitled"
		}

		content, err := spec.Generate(specGenType, title)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		specDir := filepath.Join(projectPath, "spec")
		if err := os.MkdirAll(specDir, 0755); err != nil {
			fmt.Fprintf(os.Stderr, "Error creating spec directory: %v\n", err)
			os.Exit(1)
		}

		// Sanitize filename
		safeName := strings.Map(func(r rune) rune {
			if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
				return '-'
			}
			return r
		}, title)
		filename := fmt.Sprintf("%s-%s.md", specGenType, safeName)
		outPath := filepath.Join(specDir, filename)

		if err := os.WriteFile(outPath, []byte(content), 0644); err != nil {
			fmt.Fprintf(os.Stderr, "Error writing file: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Generated %s spec: %s\n", specGenType, outPath)
	},
}

var specListCmd = &cobra.Command{
	Use:   "list",
	Short: "List spec files in a project",
	Run: func(cmd *cobra.Command, args []string) {
		projectPath, err := resolveProjectPath(specListProject)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		specDir := filepath.Join(projectPath, "spec")
		if _, err := os.Stat(specDir); os.IsNotExist(err) {
			fmt.Println("No spec directory found.")
			return
		}

		entries, err := os.ReadDir(specDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading spec directory: %v\n", err)
			os.Exit(1)
		}

		count := 0
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				info, _ := e.Info()
				size := int64(0)
				if info != nil {
					size = info.Size()
				}
				fmt.Printf("  %s (%d bytes)\n", e.Name(), size)
				count++
			}
		}
		if count == 0 {
			fmt.Println("No spec files found.")
		} else {
			fmt.Printf("\n%d spec file(s)\n", count)
		}
	},
}

var specTypesCmd = &cobra.Command{
	Use:   "types",
	Short: "List available spec types",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println("Available spec types:")
		for _, t := range spec.SpecTypes {
			fmt.Printf("  - %s\n", t)
		}
	},
}

// resolveProjectPath finds the project path from --project flag or cwd.
func resolveProjectPath(projectName string) (string, error) {
	if projectName != "" {
		p, err := project.Get(projectName)
		if err != nil {
			return "", fmt.Errorf("project not found: %s", projectName)
		}
		return p.Path, nil
	}

	// Auto-detect from cwd
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("cannot get working directory: %w", err)
	}

	projects, err := project.List()
	if err != nil {
		return "", fmt.Errorf("cannot list projects: %w", err)
	}

	for _, p := range projects {
		cleanPath := filepath.Clean(p.Path)
		if strings.HasPrefix(filepath.Clean(cwd), cleanPath) {
			return p.Path, nil
		}
	}

	return "", fmt.Errorf("no project found for current directory. Use --project flag or run from a registered project directory")
}

// --- wiki commands ---

var wikiListProject string
var wikiShowProject string
var wikiCreateProject string
var wikiCreateTitle string
var wikiCreateContent string
var wikiCreateCategory string
var wikiCreateTags string
var wikiCreateTemplate string
var wikiDeleteProject string
var wikiInitProject string
var wikiEditProject string
var wikiEditAppend string
var wikiEditSection string
var wikiEditLine int
var wikiEditLineText string
var wikiEditFind string
var wikiEditReplace string
var wikiEditSummary string
var wikiEditAuthor string
var wikiHistoryProject string
var wikiHistoryShow int
var wikiCreateSummary string
var wikiCreateAuthor string
var wikiSearchProject string
var wikiSearchRegex bool
var wikiSearchTag string
var wikiSearchCategory string
var wikiSearchTitleOnly bool
var wikiSearchCaseInsens bool
var wikiExportFormat string
var wikiExportOutput string
var wikiImportForce bool
var wikiImportDryRun bool

var wikiCmd = &cobra.Command{
	Use:   "wiki",
	Short: "Manage project wiki pages",
	Long:  "Create, read, update, delete, sync, and lint wiki pages for projects.",
}

var wikiListCmd = &cobra.Command{
	Use:   "list",
	Short: "List wiki pages for a project",
	Run: func(cmd *cobra.Command, args []string) {
		if wikiListProject == "" {
			fmt.Fprintln(os.Stderr, "Error: --project is required")
			os.Exit(1)
		}

		pages, err := wiki.ListPages(wikiListProject)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		if len(pages) == 0 {
			fmt.Println("No wiki pages found.")
			return
		}

		fmt.Printf("%-30s %-40s %-15s %s\n", "SLUG", "TITLE", "CATEGORY", "UPDATED")
		fmt.Println(strings.Repeat("-", 110))
		for _, p := range pages {
			updated := p.UpdatedAt.Format("2006-01-02 15:04")
			fmt.Printf("%-30s %-40s %-15s %s\n", p.Slug, p.Title, p.Category, updated)
		}
	},
}

var wikiShowCmd = &cobra.Command{
	Use:   "show <slug>",
	Short: "Show a wiki page",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		slug := args[0]
		if wikiShowProject == "" {
			fmt.Fprintln(os.Stderr, "Error: --project is required")
			os.Exit(1)
		}

		page, err := wiki.GetPage(wikiShowProject, slug)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		if page == nil {
			fmt.Fprintf(os.Stderr, "Wiki page %q not found\n", slug)
			os.Exit(1)
		}

		fmt.Printf("# %s\n\n", page.Title)
		fmt.Printf("Category: %s\n", page.Category)
		if len(page.Tags) > 0 {
			fmt.Printf("Tags: %s\n", strings.Join(page.Tags, ", "))
		}
		fmt.Printf("Updated: %s\n\n---\n\n", page.UpdatedAt.Format("2006-01-02 15:04"))
		fmt.Println(page.Content)
	},
}

var wikiSearchCmd = &cobra.Command{
	Use:   "search <query>",
	Short: "Search wiki pages with advanced options",
	Long: `Search wiki pages for a project with support for regex, tag/category filtering, and more.

Examples:
  shepherd wiki search "Go 1.25" --project shepherd
  shepherd wiki search "vulnerab.*" --project shepherd --regex --tag security
  shepherd wiki search "architecture" --project shepherd --title-only
  shepherd wiki search "Kubernetes" --project shepherd --category deployment`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		query := args[0]
		if wikiSearchProject == "" {
			fmt.Fprintln(os.Stderr, "Error: --project is required")
			os.Exit(1)
		}

		results, err := wiki.SearchPagesAdvanced(wikiSearchProject, wiki.SearchOptions{
			Query:           query,
			Regex:           wikiSearchRegex,
			Tag:             wikiSearchTag,
			Category:        wikiSearchCategory,
			TitleOnly:       wikiSearchTitleOnly,
			CaseInsensitive: wikiSearchCaseInsens,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		if len(results) == 0 {
			fmt.Printf("No results found for %q in project %q\n", query, wikiSearchProject)
			return
		}

		totalMatches := 0
		for _, r := range results {
			totalMatches += len(r.Matches)
		}

		fmt.Printf("Search results for %q in %q (%d pages, %d matches):\n\n", query, wikiSearchProject, len(results), totalMatches)

		for _, r := range results {
			fmt.Printf("📄 %s\n", r.Slug)
			fmt.Printf("   %s", r.Title)
			if r.Category != "" {
				fmt.Printf(" [%s]", r.Category)
			}
			if len(r.Tags) > 0 {
				fmt.Printf(" [%s]", strings.Join(r.Tags, ", "))
			}
			fmt.Println()

			for _, m := range r.Matches {
				if m.LineNum == 0 {
					fmt.Printf("   ↪ %s\n", m.Line)
				} else {
					fmt.Printf("   %4d: %s\n", m.LineNum, m.Line)
				}
			}
			fmt.Println()
		}
	},
}

var wikiCreateCmd = &cobra.Command{
	Use:   "create <slug>",
	Short: "Create a wiki page",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		slug := args[0]
		if wikiCreateProject == "" {
			fmt.Fprintln(os.Stderr, "Error: --project is required")
			os.Exit(1)
		}
		if wikiCreateTitle == "" {
			fmt.Fprintln(os.Stderr, "Error: --title is required")
			os.Exit(1)
		}

		var tags []string
		if wikiCreateTags != "" {
			tags = strings.Split(wikiCreateTags, ",")
			for i := range tags {
				tags[i] = strings.TrimSpace(tags[i])
			}
		}

		content := wikiCreateContent
		if wikiCreateTemplate != "" {
			template := wiki.ResolveTemplate(wikiCreateProject, wikiCreateTemplate)
			data := wiki.NewTemplateDataWithContent(wikiCreateTitle, slug, wikiCreateContent)
			content = wiki.ProcessTemplate(template, data)
		}

		_, err := wiki.CreatePageWithOptions(wikiCreateProject, slug, wikiCreateTitle, wikiCreateCategory, content, tags, wiki.PageChangeOptions{
			Summary: wikiCreateSummary,
			Author:  wikiCreateAuthor,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Created wiki page: %s (%s)\n", slug, wikiCreateTitle)
	},
}

var wikiDeleteCmd = &cobra.Command{
	Use:   "delete <slug>",
	Short: "Delete a wiki page",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		slug := args[0]
		if wikiDeleteProject == "" {
			fmt.Fprintln(os.Stderr, "Error: --project is required")
			os.Exit(1)
		}

		if err := wiki.DeletePage(wikiDeleteProject, slug); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Deleted wiki page: %s\n", slug)
	},
}

var wikiSyncCmd = &cobra.Command{
	Use:   "sync <project>",
	Short: "Sync wiki pages from disk",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]

		if err := wiki.SyncFromDisk(projectName); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Wiki sync complete for project: %s\n", projectName)
	},
}

var wikiLintCmd = &cobra.Command{
	Use:   "lint <project>",
	Short: "Lint wiki pages for issues",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]

		issues := wiki.Lint(projectName)
		if len(issues) == 0 {
			fmt.Println("No issues found.")
			return
		}

		fmt.Printf("Found %d issue(s):\n\n", len(issues))
		for _, issue := range issues {
			fmt.Printf("[%s] %s: %s\n", strings.ToUpper(issue.Type), issue.Slug, issue.Message)
		}
	},
}

var wikiInitCmd = &cobra.Command{
	Use:   "init <project>",
	Short: "Initialize default wiki pages for a project",
	Long:  "Creates default wiki pages (Architecture, Code Patterns, Troubleshooting, Lessons Learned) for the specified project. Existing pages are not overwritten.",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]

		if wiki.WikiInitialized(projectName) {
			fmt.Printf("Wiki for project '%s' is already initialized.\n", projectName)
			return
		}

		if err := wiki.InitializeWiki(projectName); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to initialize wiki: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Wiki initialized for project '%s' (4 default pages created).\n", projectName)
	},
}

var wikiTemplatesCmd = &cobra.Command{
	Use:   "templates <project>",
	Short: "List available wiki templates for a project",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]

		tpls := wiki.LoadProjectTemplates(projectName)
		if len(tpls) == 0 {
			fmt.Println("No project-level templates found.")
			fmt.Println("\nBuilt-in templates:")
			for name := range wiki.BuiltinTemplateNames() {
				fmt.Printf("  - %s\n", name)
			}
			fmt.Println("\nTo add custom templates, create files in:")
			fmt.Printf("  %s\n", wiki.ProjectTemplatesDir(projectName))
			return
		}

		fmt.Println("Project templates:")
		for _, name := range tpls {
			fmt.Printf("  - %s\n", name)
		}
		fmt.Println("\nBuilt-in templates:")
		for name := range wiki.BuiltinTemplateNames() {
			fmt.Printf("  - %s\n", name)
		}
	},
}

var wikiEditCmd = &cobra.Command{
	Use:   "edit <slug>",
	Short: "Partially edit a wiki page",
	Long:  "Edit a wiki page without overwriting the entire content. Supports --append, --section, --line, and --find/--replace flags. A .bak backup of the original file is created automatically.",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		slug := args[0]
		if wikiEditProject == "" {
			fmt.Fprintln(os.Stderr, "Error: --project is required")
			os.Exit(1)
		}

		opts := &wiki.PartialEditOptions{
			Append:   wikiEditAppend,
			Section:  wikiEditSection,
			LineNum:  wikiEditLine,
			Find:     wikiEditFind,
			Replace:  wikiEditReplace,
			LineText: wikiEditLineText,
			Summary:  wikiEditSummary,
			Author:   wikiEditAuthor,
		}
		// Distinguish "flag passed with an empty value" (delete/clear) from
		// "flag absent" (validation error).
		if cmd.Flags().Changed("replace") {
			opts.ReplaceSet = true
		}
		if cmd.Flags().Changed("line-text") {
			opts.LineTextSet = true
		}

		page, err := wiki.PartiallyEditPage(wikiEditProject, slug, opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Edited wiki page: %s (%s)\n", slug, page.Title)
	},
}

var wikiHistoryCmd = &cobra.Command{
	Use:   "history <slug>",
	Short: "Show version history of a wiki page",
	Long:  "Display the change history for a wiki page. Use --show <index> to display the content of a specific version.",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		slug := args[0]
		if wikiHistoryProject == "" {
			fmt.Fprintln(os.Stderr, "Error: --project is required")
			os.Exit(1)
		}

		// Check if page exists
		_, err := wiki.GetPage(wikiHistoryProject, slug)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		versions, err := wiki.PageVersionHistory(wikiHistoryProject, slug)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		if len(versions) == 0 {
			fmt.Printf(i18n.T().Wiki.NoHistoryFmt+"\n", slug)
			return
		}

		// If --show is specified, display the content of that version
		if wikiHistoryShow > 0 {
			// Sort ascending for 1-indexed display
			sorted := make([]*ent.WikiPageVersion, len(versions))
			copy(sorted, versions)
			for i := len(sorted) / 2; i < len(sorted); i++ {
				j := len(sorted) - 1 - i
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}

			if wikiHistoryShow > len(sorted) {
				fmt.Fprintf(os.Stderr, "Error: version index %d out of range (1-%d)\n", wikiHistoryShow, len(sorted))
				os.Exit(1)
			}

			v := sorted[wikiHistoryShow-1]
			fmt.Printf(i18n.T().Wiki.VersionHeaderFmt+"\n\n", slug, wikiHistoryShow)
			fmt.Printf("Date:   %s\n", v.CreatedAt.Format("2006-01-02 15:04"))
			fmt.Printf("Summary: %s\n", v.Summary)
			if v.Author != "" {
				fmt.Printf("Author: %s\n", v.Author)
			}
			fmt.Printf("\n---\n\n%s\n", v.Content)
			return
		}

		// Display formatted history
		output, err := wiki.PageVersionHistoryFormatted(wikiHistoryProject, slug)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Print(output)
	},
}

var wikiExportCmd = &cobra.Command{
	Use:   "export <project>",
	Short: "Export wiki pages to files",
	Long: `Export all wiki pages for a project to markdown or HTML files.

Formats:
  markdown  - Each page as a separate .md file (default)
  single-md - All pages merged into one markdown file
  html      - All pages converted to a single HTML document

Examples:
  shepherd wiki export myproject
  shepherd wiki export myproject --format single-md --output wiki-export.md
  shepherd wiki export myproject --format html --output wiki.html`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]

		err := wiki.ExportAll(wiki.ExportOptions{
			Project: projectName,
			Format:  wikiExportFormat,
			Output:  wikiExportOutput,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	},
}

var wikiImportCmd = &cobra.Command{
	Use:   "import <project> <path>",
	Short: "Import wiki pages from files",
	Long: `Import wiki pages from markdown files into a project.

When path is a directory, all .md files are imported. Files under an
entities/ subdirectory are imported with the entity category.
Frontmatter (title, tags) is automatically extracted.

Examples:
  shepherd wiki import myproject ./wiki-backup/
  shepherd wiki import myproject ./page.md
  shepherd wiki import myproject ./wiki-backup/ --force
  shepherd wiki import myproject ./wiki-backup/ --dry-run`,
	Args: cobra.ExactArgs(2),
	Run: func(cmd *cobra.Command, args []string) {
		projectName := args[0]
		inputPath := args[1]

		err := wiki.ImportAll(wiki.ImportOptions{
			Project: projectName,
			Path:    inputPath,
			Force:   wikiImportForce,
			DryRun:  wikiImportDryRun,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	},
}

func init() {
	rootCmd.Version = version
	rootCmd.SetVersionTemplate(fmt.Sprintf("shepherd version {{.Version}} (built %s)\n", buildTime))

	rootCmd.AddCommand(appCmd)

	// Register config commands
	configCmd.AddCommand(configGetCmd)
	configCmd.AddCommand(configSetCmd)
	configCmd.AddCommand(configPathCmd)
	rootCmd.AddCommand(configCmd)

	// Register endpoints commands (embedded.yaml catalog for agents/humans)
	endpointsCmd.AddCommand(endpointsListCmd)
	rootCmd.AddCommand(endpointsCmd)

	// Register spawn command
	spawnCmd.Flags().StringVarP(&spawnName, "name", "n", "", i18n.T().CLIFlagSheepName)
	spawnCmd.Flags().StringVarP(&spawnProvider, "provider", "p", "claude", "AI provider (claude, opencode, pi, grok, codex, antigravity, embedded, magi, auto)")
	spawnCmd.Flags().StringVar(&spawnModel, "model", "", i18n.T().CLIFlagSheepModel)
	rootCmd.AddCommand(spawnCmd)

	// Register flock command
	rootCmd.AddCommand(flockCmd)

	// Register set-provider command
	rootCmd.AddCommand(setProviderCmd)

	// Register rename command
	rootCmd.AddCommand(renameCmd)

	// Register recall command
	recallCmd.Flags().BoolVarP(&recallAll, "all", "a", false, i18n.T().CLIFlagRecallAll)
	rootCmd.AddCommand(recallCmd)

	// Register names command
	namesCmd.AddCommand(namesListCmd)
	namesCmd.AddCommand(namesAddCmd)
	namesCmd.AddCommand(namesRemoveCmd)
	rootCmd.AddCommand(namesCmd)

	// Register project command
	projectAddCmd.Flags().StringVarP(&projectAddDesc, "desc", "d", "", i18n.T().CLIFlagProjectDesc)
	projectCmd.AddCommand(projectAddCmd)
	projectCmd.AddCommand(projectListCmd)
	projectRemoveCmd.Flags().BoolVarP(&projectRemoveForce, "force", "f", false, "Delete the project even when threads have unmerged changes")
	projectCmd.AddCommand(projectRemoveCmd)
	rootCmd.AddCommand(projectCmd)

	// Register skill command
	skillAddCmd.Flags().StringVarP(&skillAddFile, "file", "f", "", "Path to markdown skill file (required)")
	skillAddCmd.Flags().StringVarP(&skillAddProject, "project", "p", "", "Associate with a project (sets scope to project)")
	skillAddCmd.Flags().StringVarP(&skillAddDesc, "desc", "d", "", "Skill description")
	skillAddCmd.Flags().StringVarP(&skillAddTags, "tags", "t", "", "Comma-separated tags")
	skillListCmd.Flags().StringVarP(&skillListProject, "project", "p", "", "Filter by project name")
	skillCmd.AddCommand(skillListCmd)
	skillCmd.AddCommand(skillAddCmd)
	skillCmd.AddCommand(skillRemoveCmd)
	skillCmd.AddCommand(skillShowCmd)
	skillCmd.AddCommand(skillEnableCmd)
	skillCmd.AddCommand(skillDisableCmd)
	rootCmd.AddCommand(skillCmd)

	// Register schedule command
	schedAddCmd.Flags().StringVarP(&schedAddProject, "project", "p", "", "Project name (required)")
	schedAddCmd.Flags().StringVarP(&schedAddCron, "cron", "c", "", "Cron expression (e.g., \"0 9 * * *\")")
	schedAddCmd.Flags().IntVarP(&schedAddInterval, "interval", "i", 0, "Interval in seconds")
	schedAddCmd.Flags().StringVar(&schedAddPrompt, "prompt", "", "Prompt to execute (required)")
	schedListCmd.Flags().StringVarP(&schedListProject, "project", "p", "", "Filter by project name")
	schedCmd.AddCommand(schedListCmd)
	schedCmd.AddCommand(schedAddCmd)
	schedCmd.AddCommand(schedRemoveCmd)
	schedCmd.AddCommand(schedShowCmd)
	schedCmd.AddCommand(schedEnableCmd)
	schedCmd.AddCommand(schedDisableCmd)
	schedCmd.AddCommand(schedRunCmd)
	rootCmd.AddCommand(schedCmd)

	// Register task command
	taskDiffCmd.Flags().Bool("patch", false, "print the full patch (usable with git apply)")
	taskDiffCmd.Flags().String("file", "", "print the diff of a single file")
	taskDiffCmd.Flags().Bool("live", false, "compare a running task with the current working tree")
	taskRevertCmd.Flags().Bool("dry-run", false, "show files that would change without touching the working tree")
	taskRevertCmd.Flags().Bool("yes", false, "skip the confirmation prompt")
	taskRevertCmd.Flags().Bool("undo", false, "undo a previous revert")
	taskCmd.AddCommand(taskStopCmd)
	taskCmd.AddCommand(taskDetailCmd)
	taskCmd.AddCommand(taskDiffCmd)
	taskCmd.AddCommand(taskRevertCmd)
	taskCmd.AddCommand(taskCancelAllCmd)
	rootCmd.AddCommand(taskCmd)

	// Register queue command
	queueAddCmd.Flags().IntVar(&queueAddThread, "thread", 0, "Thread ID to add the task to (default: the project's default thread)")
	queueCmd.AddCommand(queueAddCmd)
	queueCmd.AddCommand(queueListCmd)
	queueCmd.AddCommand(queueCancelCmd)
	queueCmd.AddCommand(queueClearCmd)
	queueCmd.AddCommand(queueImportIssuesCmd)
	rootCmd.AddCommand(queueCmd)

	threadCmd.AddCommand(threadListCmd)
	rootCmd.AddCommand(threadCmd)

	// Register issue command (create|list|show|update|delete|execute)
	initIssueCmd()
	rootCmd.AddCommand(issueCmd)

	// Register status command
	rootCmd.AddCommand(statusCmd)

	// Register log command
	logCmd.Flags().IntVarP(&logLimit, "limit", "n", 20, i18n.T().CLIFlagLogLimit)
	rootCmd.AddCommand(logCmd)

	// Register history command
	rootCmd.AddCommand(historyCmd)

	// Register mcp command
	mcpCmd.Flags().Bool("minimal", false, "Expose only core task tools (no browser tools), for LLMs with small context windows")
	rootCmd.AddCommand(mcpCmd)

	// Register browser command
	browserCmd.PersistentFlags().StringVarP(&browserSheepName, "sheep", "s", "", i18n.T().CLIFlagBrowserSheep)
	browserCmd.PersistentFlags().StringVarP(&browserPageName, "page", "p", "", i18n.T().CLIFlagBrowserPage)
	browserCmd.PersistentFlags().BoolVar(&browserHeadless, "headless", true, i18n.T().CLIFlagBrowserHead)
	browserOpenCmd.Flags().StringVar(&browserSelector, "selector", "", i18n.T().CLIFlagBrowserWait)
	browserGetHTMLCmd.Flags().StringVar(&browserSelector, "selector", "", "CSS selector (all if empty)")
	browserScreenshotCmd.Flags().StringVar(&browserSelector, "selector", "", i18n.T().CLIFlagBrowserCapture)
	browserFetchCmd.Flags().StringVar(&browserSelector, "selector", "", "CSS selector (text if set, HTML if empty)")
	browserCmd.AddCommand(browserOpenCmd)
	browserCmd.AddCommand(browserGetHTMLCmd)
	browserCmd.AddCommand(browserGetTextCmd)
	browserCmd.AddCommand(browserCloseCmd)
	browserCmd.AddCommand(browserListCmd)
	browserCmd.AddCommand(browserStatusCmd)
	browserCmd.AddCommand(browserScreenshotCmd)
	browserCmd.AddCommand(browserFetchCmd)
	rootCmd.AddCommand(browserCmd)

	// Register serve command
	serveCmd.Flags().BoolVarP(&serveDaemon, "daemon", "d", false, "Run as background daemon")
	serveCmd.Flags().StringVar(&serveCORSOrigin, "cors-origin", "", "Allowed CORS origins (comma-separated, overrides SHEPHERD_CORS_ORIGIN)")
	serveCmd.AddCommand(serveStopCmd)
	serveCmd.AddCommand(serveStatusCmd)
	rootCmd.AddCommand(serveCmd)
	rootCmd.AddCommand(serveForegroundCmd)

	// Register auth command
	authCmd.AddCommand(authSetupCmd)
	authCmd.AddCommand(authChangePasswordCmd)
	rootCmd.AddCommand(authCmd)

	// Register recover command
	rootCmd.AddCommand(recoverCmd)

	// Register sheep command group (reset, …)
	sheepResetCmd.Flags().BoolVar(&sheepResetClearSession, "clear-session", false, "Clear the session of the thread the sheep ran last")
	sheepResetCmd.Flags().BoolVar(&sheepResetCircuit, "reset-circuit", false, "Reset consecutive_failures (untrip circuit breaker)")
	sheepCmd.AddCommand(sheepResetCmd)
	rootCmd.AddCommand(sheepCmd)

	// Register init command
	rootCmd.AddCommand(initCmd)

	// Register spec command
	specGenerateCmd.Flags().StringVarP(&specGenType, "type", "t", "overview", "Spec type (overview|api|db-schema|db-erd|screen|flow|requirements|infra|env)")
	specGenerateCmd.Flags().StringVarP(&specGenName, "name", "n", "", "Document title")
	specGenerateCmd.Flags().StringVarP(&specGenProject, "project", "p", "", "Project name (auto-detect from cwd if omitted)")
	specListCmd.Flags().StringVarP(&specListProject, "project", "p", "", "Project name (auto-detect from cwd if omitted)")
	specCmd.AddCommand(specGenerateCmd)
	specCmd.AddCommand(specListCmd)
	specCmd.AddCommand(specTypesCmd)
	rootCmd.AddCommand(specCmd)

	// Register wiki command
	wikiListCmd.Flags().StringVarP(&wikiListProject, "project", "p", "", "Project name (required)")
	wikiShowCmd.Flags().StringVarP(&wikiShowProject, "project", "p", "", "Project name (required)")
	wikiCreateCmd.Flags().StringVarP(&wikiCreateProject, "project", "p", "", "Project name (required)")
	wikiCreateCmd.Flags().StringVarP(&wikiCreateTitle, "title", "t", "", "Page title (required)")
	wikiCreateCmd.Flags().StringVarP(&wikiCreateContent, "content", "c", "", "Page content")
	wikiCreateCmd.Flags().StringVarP(&wikiCreateCategory, "category", "C", "", "Page category")
	wikiCreateCmd.Flags().StringVarP(&wikiCreateTags, "tags", "T", "", "Comma-separated tags")
	wikiCreateCmd.Flags().StringVarP(&wikiCreateTemplate, "template", "m", "", "Template name (config wiki.templates.<name> or .shepherd/templates/<name>.md)")
	wikiCreateCmd.Flags().StringVarP(&wikiCreateSummary, "summary", "S", "", "Change summary for version history")
	wikiCreateCmd.Flags().StringVar(&wikiCreateAuthor, "author", "", "Author name for version history")
	wikiDeleteCmd.Flags().StringVarP(&wikiDeleteProject, "project", "p", "", "Project name (required)")
	wikiInitCmd.Flags().StringVarP(&wikiInitProject, "project", "p", "", "Project name (required)")
	wikiEditCmd.Flags().StringVarP(&wikiEditProject, "project", "p", "", "Project name (required)")
	wikiEditCmd.Flags().StringVarP(&wikiEditAppend, "append", "a", "", "Append text to end of page")
	wikiEditCmd.Flags().StringVarP(&wikiEditSection, "section", "s", "", "Replace the body of the section with this heading text (any level; \"## \" prefix optional)")
	wikiEditCmd.Flags().IntVarP(&wikiEditLine, "line", "l", 0, "Replace line at given number (1-indexed, use with --line-text)")
	wikiEditCmd.Flags().StringVar(&wikiEditLineText, "line-text", "", "New text for --section or --line. Empty value with --section clears the section body")
	wikiEditCmd.Flags().StringVarP(&wikiEditFind, "find", "f", "", "Pattern to find (regex applied to the whole page; can match across lines)")
	wikiEditCmd.Flags().StringVarP(&wikiEditReplace, "replace", "r", "", "Replacement text for --find (may span lines, supports $1 backreferences). Empty value deletes the match")
	wikiEditCmd.Flags().StringVarP(&wikiEditSummary, "summary", "S", "", "Change summary for version history")
	wikiEditCmd.Flags().StringVar(&wikiEditAuthor, "author", "", "Author name for version history")
	wikiHistoryCmd.Flags().StringVarP(&wikiHistoryProject, "project", "p", "", "Project name (required)")
	wikiHistoryCmd.Flags().IntVarP(&wikiHistoryShow, "show", "n", 0, "Show content of specific version (1-indexed)")
	wikiSearchCmd.Flags().StringVarP(&wikiSearchProject, "project", "p", "", "Project name (required)")
	wikiSearchCmd.Flags().BoolVarP(&wikiSearchRegex, "regex", "E", false, "Interpret query as a regular expression")
	wikiSearchCmd.Flags().StringVarP(&wikiSearchTag, "tag", "t", "", "Filter by tag")
	wikiSearchCmd.Flags().StringVarP(&wikiSearchCategory, "category", "C", "", "Filter by category")
	wikiSearchCmd.Flags().BoolVarP(&wikiSearchTitleOnly, "title-only", "T", false, "Search title only (exclude body)")
	wikiSearchCmd.Flags().BoolVarP(&wikiSearchCaseInsens, "case-insensitive", "i", true, "Case insensitive search (default: true)")
	wikiExportCmd.Flags().StringVarP(&wikiExportFormat, "format", "f", "markdown", "Export format: markdown, single-md, html")
	wikiExportCmd.Flags().StringVarP(&wikiExportOutput, "output", "o", "", "Output path (default: current directory)")
	wikiImportCmd.Flags().BoolVarP(&wikiImportForce, "force", "F", false, "Overwrite existing pages without confirmation")
	wikiImportCmd.Flags().BoolVar(&wikiImportDryRun, "dry-run", false, "Preview import without making changes")
	wikiCmd.AddCommand(wikiListCmd)
	wikiCmd.AddCommand(wikiShowCmd)
	wikiCmd.AddCommand(wikiCreateCmd)
	wikiCmd.AddCommand(wikiDeleteCmd)
	wikiCmd.AddCommand(wikiSyncCmd)
	wikiCmd.AddCommand(wikiLintCmd)
	wikiCmd.AddCommand(wikiInitCmd)
	wikiCmd.AddCommand(wikiEditCmd)
	wikiCmd.AddCommand(wikiTemplatesCmd)
	wikiCmd.AddCommand(wikiHistoryCmd)
	wikiCmd.AddCommand(wikiSearchCmd)
	wikiCmd.AddCommand(wikiExportCmd)
	wikiCmd.AddCommand(wikiImportCmd)
	wikiCmd.AddCommand(wikiHistoryCmd)
	rootCmd.AddCommand(wikiCmd)
}

func main() {
	// Cobra refuses to run after a double click in Explorer unless this is off.
	cobra.MousetrapHelpText = ""

	// A double click means "open the app". Every start from a terminal or a
	// script keeps its command-line meaning.
	if desktop.IsGUILaunch(os.Args) {
		os.Args = []string{os.Args[0], appCmd.Name()}
	}
	isApp := false
	if cmd, _, err := rootCmd.Find(os.Args[1:]); err == nil && cmd == appCmd {
		isApp = true
		desktop.HideConsole()
	}

	if err := config.Init(); err != nil {
		if isApp {
			appFail(fmt.Errorf("failed to initialize config: %w", err))
		}
		fmt.Fprintf(os.Stderr, "Failed to initialize config: %v\n", err)
		os.Exit(1)
	}

	i18n.Init(config.GetString("language"))

	// The app launcher only talks to the daemon. It must not reach the shutdown
	// handler below: Ctrl+C there marks the daemon's running tasks interrupted.
	if isApp {
		if err := rootCmd.Execute(); err != nil {
			os.Exit(1)
		}
		return
	}

	if err := db.Init(); err != nil {
		fmt.Fprintf(os.Stderr, i18n.T().CLIDBInitFailFmt, err)
		os.Exit(1)
	}
	defer db.Close()

	// Register the shepherd (목자) prompt context builder (#595). worker cannot
	// import manager directly (manager imports worker), so the wiring happens
	// here after the DB is up. Every entry point that can run a manager task —
	// daemon dispatch, chat, wiki ingest callbacks — gets the orchestrator
	// block through this callback.
	worker.SetShepherdContextProvider(manager.BuildShepherdContext)

	setupGracefulShutdown()

	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// recoverFromAbnormalTermination recovers stuck sheep and tasks from previous abnormal termination.
//
// isDaemon must be true only for the serve daemon — the sole legitimate owner
// of running tasks. Other CLI entry points (chat, single-task, tui) share the
// same SQLite DB; if they ran recovery while the daemon is alive they would
// mark the daemon's genuinely-running tasks as "interrupted" and reset its
// working sheep to idle, corrupting the queue. So non-daemon callers skip
// recovery entirely whenever a live daemon is present.
func recoverFromAbnormalTermination(isDaemon bool) {
	if !isDaemon && daemon.IsRunning() {
		return
	}

	sheepCount, err := worker.RecoverStuckSheep()
	if err != nil {
		fmt.Fprintf(os.Stderr, i18n.T().CLIWarnSheepRecoverFmt, err)
	} else if sheepCount > 0 {
		fmt.Printf(i18n.T().CLISheepRecoveredInfoFmt, sheepCount)
	}

	taskCount, err := queue.RecoverStuckTasks()
	if err != nil {
		fmt.Fprintf(os.Stderr, i18n.T().CLIWarnTaskRecoverFmt, err)
	} else if taskCount > 0 {
		fmt.Printf(i18n.T().CLITaskRecoveredInfoFmt, taskCount)
	}

}

// setupGracefulShutdown sets up signal handlers for graceful shutdown.
func setupGracefulShutdown() {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, shutdownSignals()...)

	go func() {
		sig := <-sigChan
		fmt.Printf(i18n.T().CLISignalReceivedFmt, sig)

		// Detach the shepherd wake hook (#597) before bulk recovery: a graceful
		// `shepherd stop` must not wake the 목자 for tasks it is cancelling
		// itself. The next daemon start runs startup recovery with the hook on,
		// and genuinely interrupted work wakes the shepherd there instead.
		queue.SetIssueTaskFinishedHook(nil)

		// Kill child processes first so they don't survive as orphans (and
		// keep mutating the repo) after the daemon exits. Must run before
		// the DB is marked "interrupted" so process state matches DB state.
		if killed := worker.CancelAllRunningTasks(); killed > 0 {
			fmt.Printf(i18n.T().CLITaskProcessKilledFmt, killed)
		}

		count, _ := worker.RecoverStuckSheep()
		if count > 0 {
			fmt.Printf(i18n.T().CLISheepCleanedFmt, count)
		}

		taskCount, _ := queue.RecoverStuckTasks()
		if taskCount > 0 {
			fmt.Printf(i18n.T().CLITaskInterruptedFmt, taskCount)
		}

		db.Close()
		os.Exit(0)
	}()
}
