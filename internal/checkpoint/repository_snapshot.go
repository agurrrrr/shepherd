package checkpoint

// RepositorySnapshot holds one repository's snapshot commits for a task in a
// repository bundle. Single-repository tasks keep their snapshots in the
// task's checkpoint_start, checkpoint_end, revert_pre, merge_pre and
// merge_post columns instead.
type RepositorySnapshot struct {
	Name      string `json:"name"`
	Start     string `json:"start,omitempty"`
	End       string `json:"end,omitempty"`
	StartTree string `json:"start_tree,omitempty"`
	StartHead string `json:"start_head,omitempty"`
	EndTree   string `json:"end_tree,omitempty"`
	EndHead   string `json:"end_head,omitempty"`
	MergePre  string `json:"merge_pre,omitempty"`
	MergePost string `json:"merge_post,omitempty"`
	RevertPre string `json:"revert_pre,omitempty"`
	Reverted  string `json:"reverted,omitempty"`
}

// StartEndUnchanged reports whether the task's start and end snapshots have
// the same tree and the same HEAD, so the task made no file change and no
// commit in this repository. ok is false when the snapshot record has no
// tree metadata (tasks recorded before those fields existed).
func (s RepositorySnapshot) StartEndUnchanged() (unchanged, ok bool) {
	if s.StartTree == "" || s.EndTree == "" {
		return false, false
	}
	return s.StartTree == s.EndTree && s.StartHead == s.EndHead, true
}

// StartEndTreeUnchanged reports whether the task's start and end snapshots
// have the same tree, so the task left no working-tree change in this
// repository. HEAD is ignored because revert only changes the working tree.
func (s RepositorySnapshot) StartEndTreeUnchanged() bool {
	return s.StartTree != "" && s.StartTree == s.EndTree
}
