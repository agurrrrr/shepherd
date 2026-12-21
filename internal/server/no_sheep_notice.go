package server

import (
	"github.com/agurrrrr/shepherd/internal/i18n"
	"github.com/agurrrrr/shepherd/internal/worker"
)

// noSheepNotice returns the first-run guidance when the worker pool is empty.
// The manager sheep is excluded by worker.List, so a fresh install with only
// the manager still gets the notice.
func noSheepNotice() string {
	list, err := worker.List()
	if err != nil || len(list) > 0 {
		return ""
	}
	return i18n.T().CLINoSheepGuide
}
