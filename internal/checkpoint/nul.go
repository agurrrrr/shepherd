package checkpoint

import (
	"context"
	"fmt"
	"path"
	"strings"
)

// Windows opens the name nul (and names like nul.txt) as the null device, but
// Git Bash can still make a real file with that name: for `cmd 2>nul`, and
// when it hands /dev/null as an argument to a Node program (`terser -o
// /dev/null`). Git for Windows lists such a file but cannot open or delete it.
// `git add -A` then fails for the whole folder, so a snapshot leaves these
// files out.

// NulFiles lists the untracked files named nul or nul.* beneath dir, a folder
// in a git working tree. Paths are relative to dir and use "/". With ignored
// set it lists the ones an ignore rule hides instead, without searching
// folders that are ignored as a whole. The name has no meaning outside
// Windows, so callers skip the list there.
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

// IsNulName reports whether name is the Windows null device name or an
// extension of it such as nul.txt. Windows ignores trailing spaces and dots
// and any text after the first dot when it resolves the device name.
func IsNulName(name string) bool {
	name = strings.ToLower(name)
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	return strings.TrimRight(name, " ") == "nul"
}
