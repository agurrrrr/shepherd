// Merge-state decisions for a conversation (#22). Pure functions shared by
// the merge status panel and the project settings screen so the button logic
// is testable without a browser.
//
// A thread's merge_state is one of "none", "merged", "pending" (failed or
// stopped work whose changes sit in the thread worktree) or "conflict". The
// server owns the transitions; the UI only decides which action buttons a
// state offers and how they are worded.

// conflictFiles splits a thread's stored merge_detail (newline-separated
// conflicting paths) into clean paths. Mirrors queue.ParseMergeConflictFiles.
export function conflictFiles(detail) {
	if (typeof detail !== 'string') return [];
	return detail
		.split('\n')
		.map((line) => line.trim())
		.filter((line) => line.length > 0);
}

// mergeActionsFor returns the action ids a thread's merge state offers, in
// display order: "resolve" (let a sheep fix the conflict), "merge" (retry the
// merge), "discard" (drop the worktree changes; needs confirmation).
export function mergeActionsFor(mergeState) {
	if (mergeState === 'pending') return ['merge', 'discard'];
	if (mergeState === 'conflict') return ['resolve', 'merge', 'discard'];
	return [];
}

// unmergedThreads returns the threads whose changes are not merged into the
// project folder yet — the same set that blocks lowering parallelism to 1
// (server: project.ThreadsAwaitingMerge counts pending and conflict states).
export function unmergedThreads(threads) {
	if (!Array.isArray(threads)) return [];
	return threads.filter((t) => t.merge_state === 'pending' || t.merge_state === 'conflict');
}

// parallelismOptions returns the selectable parallelism values 1..max.
export function parallelismOptions(max) {
	const n = Number(max) > 0 ? Number(max) : 1;
	return Array.from({ length: n }, (_, i) => i + 1);
}