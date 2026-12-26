package worker

import (
	"fmt"
	"slices"
	"strings"

	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/agurrrrr/shepherd/internal/i18n"
)

// effortForRun returns the effort setting (effort_<provider>) to put on the
// command line of one run, or "" to put none. Every provider with an effort
// option calls it where it builds its arguments:
//
//	model := runModel(opts.Model, "model_claude")
//	levels := config.CLIModelEffortLevels("claude", model)
//	if effort := effortForRun("claude", model, levels, opts.OnOutput); effort != "" {
//		args = append(args, "--effort", effort)
//	}
//
// levels has the meaning of config.CLIModelOption.EffortLevels. The setting is
// chosen for the global model, but a task, issue, project or sheep can run
// another one. When levels says that the model does not take the setting, the
// run goes without it and one line in the task output says so. When levels is
// nil nobody knows, and the CLI gets the setting as it is.
func effortForRun(provider, model string, levels []string, onOutput func(string)) string {
	effort := strings.TrimSpace(config.GetString("effort_" + provider))
	if effort == "" || levels == nil || slices.Contains(levels, effort) {
		return effort
	}
	if model == "" {
		model = i18n.T().Server.ProviderDefaultModel
	}
	if onOutput != nil {
		onOutput(fmt.Sprintf(i18n.T().Worker.EffortSkippedFmt, effort, model) + "\n")
	}
	return ""
}
