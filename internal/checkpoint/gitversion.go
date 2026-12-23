package checkpoint

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
)

// MergeTree passes --merge-base to `git merge-tree --write-tree`, which git
// has had since 2.40.
const minGitMajor, minGitMinor = 2, 40

var gitVersionOK atomic.Bool

// CheckGitVersion reports an error when the git in PATH is older than
// MergeTree needs, for example "git 2.40 or newer is required (found 2.39.5)".
// A passing check is remembered for the life of the process. Until then every
// call runs `git --version`, so an upgraded git is picked up without a restart.
func CheckGitVersion(ctx context.Context) error {
	if gitVersionOK.Load() {
		return nil
	}
	out, err := GitOutput(ctx, ".", nil, nil, "--version")
	if err != nil {
		return err
	}
	var major, minor int
	if _, err := fmt.Sscanf(string(out), "git version %d.%d", &major, &minor); err != nil {
		return fmt.Errorf("cannot read the git version from %q", strings.TrimSpace(string(out)))
	}
	if major < minGitMajor || (major == minGitMajor && minor < minGitMinor) {
		return fmt.Errorf("git %d.%d or newer is required (found %s)",
			minGitMajor, minGitMinor, strings.Fields(string(out))[2])
	}
	gitVersionOK.Store(true)
	return nil
}
