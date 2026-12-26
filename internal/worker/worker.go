package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/agurrrrr/shepherd/ent"
	"github.com/agurrrrr/shepherd/ent/sheep"
	entTask "github.com/agurrrrr/shepherd/ent/task"
	"github.com/agurrrrr/shepherd/internal/assign"
	"github.com/agurrrrr/shepherd/internal/browser"
	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/db"
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/names"
)

// Sentinel errors from Rename so REST handlers can map causes to status codes
// (404 not found, 409 conflict for taken names and working sheep) without
// string-matching error text. The CLI keeps printing the wrapped message.
var (
	ErrSheepNotFound   = errors.New("sheep not found")
	ErrSheepNameExists = errors.New("sheep name already exists")
	ErrSheepWorking    = errors.New("sheep is currently working")
)

// CreateOptions contains options for sheep creation
type CreateOptions struct {
	Name     string
	Provider string // "claude", "opencode", "auto"
	Model    string // optional; empty means the provider's global default model
}

// Create creates a new sheep with the given name.
// If name is empty, assigns the next available name from the pool.
func Create(name string) (*ent.Sheep, error) {
	return CreateWithOptions(CreateOptions{Name: name, Provider: "claude"})
}

// CreateWithOptions creates a new sheep with options.
func CreateWithOptions(opts CreateOptions) (*ent.Sheep, error) {
	ctx := context.Background()
	client := db.Client()

	// Custom names use the same rule as Rename (names.ValidateCustom); empty
	// means "assign the next pool name" (#38).
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		usedNames, err := getUsedNames(ctx, client)
		if err != nil {
			return nil, err
		}
		name = names.GetNext(usedNames)
		if name == "" {
			return nil, fmt.Errorf("no available names (max %d sheep)", names.Count())
		}
	} else {
		if err := names.ValidateCustom(name); err != nil {
			return nil, err
		}
	}

	// Check if already exists
	exists, err := client.Sheep.Query().
		Where(sheep.Name(name)).
		Exist(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query sheep: %w", err)
	}
	if exists {
		return nil, fmt.Errorf("'%s' already exists", name)
	}

	// Validate provider
	provider := opts.Provider
	if provider == "" {
		provider = "claude"
	}
	if err := sheep.ProviderValidator(sheep.Provider(provider)); err != nil {
		return nil, fmt.Errorf("'%s' is not a valid provider (claude, opencode, pi, grok, codex, antigravity, embedded, magi, auto)", provider)
	}

	// Create sheep
	create := client.Sheep.Create().
		SetName(name).
		SetStatus(sheep.StatusIdle).
		SetProvider(sheep.Provider(provider))
	if opts.Model != "" {
		create = create.SetModel(opts.Model)
	}
	s, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create sheep: %w", err)
	}

	return s, nil
}

// Delete deletes a sheep by name.
func Delete(name string) error {
	ctx := context.Background()
	client := db.Client()

	// Look up the sheep
	s, err := client.Sheep.Query().
		Where(sheep.Name(name)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("'%s' not found", name)
		}
		return fmt.Errorf("failed to query sheep: %w", err)
	}

	// Delete the sheep
	if err := client.Sheep.DeleteOne(s).Exec(ctx); err != nil {
		return fmt.Errorf("failed to delete sheep: %w", err)
	}

	return nil
}

// DeleteAll deletes all sheep.
func DeleteAll() (int, error) {
	ctx := context.Background()
	client := db.Client()

	count, err := client.Sheep.Delete().Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to delete all sheep: %w", err)
	}

	return count, nil
}

// List returns all sheep (excluding the manager).
func List() ([]*ent.Sheep, error) {
	ctx := context.Background()
	client := db.ReadClient()

	sheepList, err := client.Sheep.Query().
		Where(sheep.NameNEQ(names.ManagerName)).
		Order(ent.Asc(sheep.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list sheep: %w", err)
	}

	return sheepList, nil
}

// Get returns a sheep by name.
func Get(name string) (*ent.Sheep, error) {
	ctx := context.Background()
	client := db.Client()

	s, err := client.Sheep.Query().
		Where(sheep.Name(name)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("'%s' not found", name)
		}
		return nil, fmt.Errorf("failed to query sheep: %w", err)
	}

	return s, nil
}

// UpdateStatus updates the status of a sheep.
func UpdateStatus(name string, status sheep.Status) error {
	ctx := context.Background()
	client := db.Client()

	count, err := client.Sheep.Update().
		Where(sheep.Name(name)).
		SetStatus(status).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to update sheep status: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("'%s' not found", name)
	}

	return nil
}

// getUsedNames returns all used sheep names.
func getUsedNames(ctx context.Context, client *ent.Client) ([]string, error) {
	sheepList, err := client.Sheep.Query().All(ctx)
	if err != nil {
		return nil, err
	}

	var usedNames []string
	for _, s := range sheepList {
		usedNames = append(usedNames, s.Name)
	}
	return usedNames, nil
}

// StatusToKorean converts sheep status to a display string.
func StatusToKorean(status sheep.Status) string {
	switch status {
	case sheep.StatusIdle:
		return "idle"
	case sheep.StatusWorking:
		return "working"
	case sheep.StatusError:
		return "error"
	default:
		return string(status)
	}
}

// Rename changes a sheep's name to a user-chosen name. Create accepts the same
// arbitrary names — users can give their sheep custom names like "감자" or "쫑쫑이".
//
// Guards (issue #638 §6): the new name goes through names.ValidateCustom, the
// manager sheep is off-limits, and a sheep that is working cannot be renamed.
// The busy check lives here — not in the REST handler — so the CLI
// `shepherd rename` gets the same protection: interactive.runningTasks and the
// browser session map are both keyed by sheep name, so renaming mid-run would
// disconnect stop, prompt injection, and output piping.
//
// Per-sheep directories move with the name: the personal memory directory
// (~/.shepherd/sheep/<name>/) and the browser profile (~/.shepherd/browser/<name>/,
// which holds saved login cookies). A failed move rolls the DB name back so the
// three never drift apart.
func Rename(oldName, newName string) error {
	ctx := context.Background()
	client := db.Client()

	newName = strings.TrimSpace(newName)
	if err := names.ValidateCustom(newName); err != nil {
		return fmt.Errorf("invalid sheep name: %w", err)
	}
	if names.IsManager(oldName) {
		return fmt.Errorf("the manager sheep cannot be renamed")
	}
	if oldName == newName {
		return nil
	}

	s, err := client.Sheep.Query().
		Where(sheep.Name(oldName)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("'%s': %w", oldName, ErrSheepNotFound)
		}
		return fmt.Errorf("failed to query sheep: %w", err)
	}

	if s.Status == sheep.StatusWorking || IsTaskRunning(oldName) {
		return fmt.Errorf("'%s' is working — stop its task before renaming: %w", oldName, ErrSheepWorking)
	}

	exists, err := client.Sheep.Query().
		Where(sheep.Name(newName)).
		Exist(ctx)
	if err != nil {
		return fmt.Errorf("failed to query sheep: %w", err)
	}
	if exists {
		return fmt.Errorf("'%s' already exists: %w", newName, ErrSheepNameExists)
	}

	// Check personal memory directory preconditions before touching DB so we
	// can fail fast without leaving DB and FS out of sync.
	oldDir := config.GetSheepMemoryDir(oldName)
	newDir := config.GetSheepMemoryDir(newName)
	hasOldDir := false
	if info, err := os.Stat(oldDir); err == nil && info.IsDir() {
		hasOldDir = true
		if _, err := os.Stat(newDir); err == nil {
			return fmt.Errorf("memory directory for '%s' already exists at %s", newName, newDir)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("failed to check memory dir: %w", err)
		}
	}

	// Browser profile preconditions likewise: an existing profile under the new
	// name would be silently swallowed by the move, and an open session means a
	// live chromium is holding the directory.
	if err := browser.PrepareProfileRename(oldName, newName); err != nil {
		return err
	}

	updated, err := client.Sheep.UpdateOne(s).SetName(newName).Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to rename sheep: %w", err)
	}

	if hasOldDir {
		if err := os.Rename(oldDir, newDir); err != nil {
			// Rollback DB rename so memory dir and sheep name stay aligned.
			if _, rbErr := client.Sheep.UpdateOne(updated).SetName(oldName).Save(ctx); rbErr != nil {
				return fmt.Errorf("failed to move memory dir (%w); rollback also failed: %v", err, rbErr)
			}
			return fmt.Errorf("failed to move memory dir from %s to %s: %w", oldDir, newDir, err)
		}
	}

	if err := browser.CommitProfileRename(oldName, newName); err != nil {
		// Undo everything: DB name and the memory directory both go back.
		if hasOldDir {
			_ = os.Rename(newDir, oldDir)
		}
		if _, rbErr := client.Sheep.UpdateOne(updated).SetName(oldName).Save(ctx); rbErr != nil {
			return fmt.Errorf("failed to move browser profile (%w); DB rollback also failed: %v", err, rbErr)
		}
		return fmt.Errorf("failed to move browser profile: %w", err)
	}

	return nil
}

// UpdateProvider updates the provider of a sheep. Thread sessions stay: a
// thread resumes its session only on the provider that created it. A model
// belongs to the provider it was chosen for, so a change to another provider
// clears the sheep's model (assign.Pref.Apply) and, for the manager, the
// shepherd_model setting its tasks run on.
func UpdateProvider(name string, provider string) error {
	ctx := context.Background()

	// Validate provider
	if err := sheep.ProviderValidator(sheep.Provider(provider)); err != nil {
		return fmt.Errorf("'%s' is not a valid provider (claude, opencode, pi, grok, codex, antigravity, embedded, magi, auto)", provider)
	}

	tx, err := db.Client().Tx(ctx)
	if err != nil {
		return fmt.Errorf("failed to start transaction: %w", err)
	}
	s, err := tx.Sheep.Query().Where(sheep.Name(name)).Only(ctx)
	if err != nil {
		_ = tx.Rollback()
		if ent.IsNotFound(err) {
			return fmt.Errorf("'%s' not found", name)
		}
		return fmt.Errorf("failed to update sheep provider: %w", err)
	}

	edit := assign.Edit{Provider: &provider}
	if names.IsManager(s.Name) {
		setting := assign.Pref{Provider: string(s.Provider), Model: config.GetString("shepherd_model")}
		if setting.Model != "" && setting.Apply(edit, "").Model == "" {
			if err := config.Set("shepherd_model", ""); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("failed to update sheep provider: %w", err)
			}
		}
	}
	next := assign.Pref{Provider: string(s.Provider), Model: s.Model}.Apply(edit, "")
	update := tx.Sheep.UpdateOneID(s.ID).SetProvider(sheep.Provider(next.Provider))
	if next.Model == "" {
		update = update.ClearModel()
	}
	if _, err := update.Save(ctx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("failed to update sheep provider: %w", err)
	}
	return tx.Commit()
}

// UpdateModel updates the model of a sheep. An empty model clears the field so
// the sheep follows its provider's global default model. Unlike a provider
// change, the session stays: the session system belongs to the provider, not
// to the model.
func UpdateModel(name string, model string) error {
	ctx := context.Background()
	client := db.Client()

	update := client.Sheep.Update().Where(sheep.Name(name))
	if model == "" {
		update = update.ClearModel()
	} else {
		update = update.SetModel(model)
	}

	count, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to update sheep model: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("'%s' not found", name)
	}

	return nil
}

// RunningTaskBySheep maps each sheep name to the task it is running right now.
// A sheep runs at most one task at a time, so the map holds at most one entry
// per sheep; sheep without a running task are absent.
func RunningTaskBySheep() (map[string]*ent.Task, error) {
	ctx := context.Background()
	client := db.ReadClient()

	tasks, err := client.Task.Query().
		Where(entTask.StatusEQ(entTask.StatusRunning)).
		WithSheep().
		WithProject().
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list running tasks: %w", err)
	}

	out := make(map[string]*ent.Task, len(tasks))
	for _, t := range tasks {
		if t.Edges.Sheep != nil {
			out[t.Edges.Sheep.Name] = t
		}
	}
	return out, nil
}

// ProviderDisplayName converts provider to a display string.
func ProviderDisplayName(provider sheep.Provider) string {
	switch provider {
	case sheep.ProviderClaude:
		return "Claude"
	case sheep.ProviderOpencode:
		return GetOpenCodeDisplayName()
	case sheep.ProviderPi:
		return "Pi"
	case sheep.ProviderGrok:
		return "Grok"
	case sheep.ProviderCodex:
		return "Codex"
	case sheep.ProviderAntigravity:
		return "Antigravity"
	case sheep.ProviderEmbedded:
		return i18n.T().Provider.Embedded
	case sheep.ProviderAuto:
		return "auto"
	default:
		return string(provider)
	}
}

// ProviderToKorean is an alias for ProviderDisplayName (backward compat).
func ProviderToKorean(provider sheep.Provider) string {
	return ProviderDisplayName(provider)
}

// ProviderEmoji returns emoji for provider.
func ProviderEmoji(provider sheep.Provider) string {
	switch provider {
	case sheep.ProviderClaude:
		return "🟠" // Claude = orange
	case sheep.ProviderOpencode:
		return "🟢" // OpenCode = green
	case sheep.ProviderPi:
		return "🟣" // Pi = purple
	case sheep.ProviderGrok:
		return "⚫" // Grok = black (xAI)
	case sheep.ProviderCodex:
		return "🟤" // Codex = brown
	case sheep.ProviderAntigravity:
		return "🟡" // Antigravity = yellow
	case sheep.ProviderEmbedded:
		return "🔶" // Embedded = orange diamond
	case sheep.ProviderMagi:
		return "🧠" // Magi = multi-model consensus
	case sheep.ProviderAuto:
		return "🔵" // Auto = blue
	default:
		return "⚪"
	}
}

// GetOpenCodeDisplayName returns the display name for OpenCode provider
func GetOpenCodeDisplayName() string {
	cfg, err := config.LoadOpenCodeConfig()
	if err != nil || cfg == nil {
		return "opencode"
	}
	return cfg.GetModelDisplayName()
}

// GetProvider returns the provider of a sheep by name.
func GetProvider(name string) (sheep.Provider, error) {
	ctx := context.Background()
	client := db.Client()

	s, err := client.Sheep.Query().
		Where(sheep.Name(name)).
		Only(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to query sheep: %w", err)
	}

	return s.Provider, nil
}

// GetOrCreateManager returns the manager sheep, creating it if it doesn't exist.
// The manager is a special sheep that handles shepherd commands.
func GetOrCreateManager() (*ent.Sheep, error) {
	ctx := context.Background()
	client := db.Client()

	// Check if manager already exists
	s, err := client.Sheep.Query().
		Where(sheep.Name(names.ManagerName)).
		Only(ctx)
	if err == nil {
		return s, nil
	}
	if !ent.IsNotFound(err) {
		return nil, fmt.Errorf("failed to query manager: %w", err)
	}

	// Create manager
	s, err = client.Sheep.Create().
		SetName(names.ManagerName).
		SetStatus(sheep.StatusIdle).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create manager: %w", err)
	}

	return s, nil
}
