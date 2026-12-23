package checkpoint

// RepositorySnapshot holds one repository's snapshot commits for a task in a
// repository bundle. Single-repository tasks keep their snapshots in the
// task's checkpoint_start, checkpoint_end, revert_pre, merge_pre and
// merge_post columns instead.
type RepositorySnapshot struct {
	Name      string `json:"name"`
	Start     string `json:"start,omitempty"`
	End       string `json:"end,omitempty"`
	MergePre  string `json:"merge_pre,omitempty"`
	MergePost string `json:"merge_post,omitempty"`
	RevertPre string `json:"revert_pre,omitempty"`
	Reverted  string `json:"reverted,omitempty"`
}
