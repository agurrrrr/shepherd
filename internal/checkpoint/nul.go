package checkpoint

import (
	"context"
	"fmt"
	"path"
	"strings"
)

// Windows opens the name nul as the null device, but Git Bash can still make a
// real file called nul: for `cmd 2>nul`, and when it hands /dev/null as an
// argument to a Node program (`terser -o /dev/null`). Git for Windows lists
// such a file but cannot open or delete it. `git add -A` then fails for the
// whole folder, so a snapshot leaves these files out.

// NulFiles lists the untracked files called nul beneath dir, a folder in a git
// working tree. Paths are relative to dir and use "/". With ignored set it
// lists the ones an ignore rule hides instead, without searching folders that
// are ignored as a whole. The name has no meaning outside Windows, so callers
// skip the list there.
func NulFiles(ctx context.Context, dir string, ignored bool) ([]string, error) {
	args := []string{"ls-files", "--others", "--exclude-standard", "-z"}
	if ignored {
		args = append(args, "--ignored", "--directory")
	}
	out, err := GitOutput(ctx, dir, nil, nil, append(args, "--", ".")...)
	if err != nil {
		return nil, fmt.Errorf("list files called nul: %w", err)
	}
	var files []string
	for _, p := range splitNul(out) {
		if IsNulName(path.Base(p)) {
			files = append(files, p)
		}
	}
	return files, nil
}

// IsNulName reports whether name is the Windows null device name.
func IsNulName(name string) bool { return strings.EqualFold(name, "nul") }
