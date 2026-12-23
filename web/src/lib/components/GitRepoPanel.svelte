<script>
	import { apiGet, apiPost } from '$lib/api.js';
	import { t } from '$lib/i18n/index.js';
	import DiffView from './DiffView.svelte';

	// One instance per repository: GitGraph remounts this component when the
	// selection changes, so every piece of state below belongs to exactly one
	// repository and a slow response from the previous one lands in a
	// component that is already gone.
	let { projectName = '', repoPath = '', subTab = 'commits', onSelectSubTab } = $props();

	// Commits
	let commits = $state([]);
	let commitsTotal = $state(0);
	let commitsLoading = $state(false);
	let commitsLoaded = $state(false);
	let selectedCommit = $state(null);
	let commitDetail = $state(null);
	let detailLoading = $state(false);

	// Branches
	let branches = $state([]);
	let branchesLoading = $state(false);
	let branchesLoaded = $state(false);

	// Changes — server returns {branch, upstream, ahead, behind, detached, files: [{path, index, work_tree}]}
	let changesData = $state({ branch: '', upstream: '', ahead: 0, behind: 0, detached: false, files: [] });
	let changesLoading = $state(false);
	let changesLoaded = $state(false);

	// Commit/push/fetch/pull state
	let commitMessage = $state('');
	let commitSignoff = $state(false);
	let commitBusy = $state(false);
	let commitError = $state('');
	let pushBusy = $state(false);
	let fetchBusy = $state(false);
	let pullBusy = $state(false);
	// One result line shared by push, fetch, and pull — the latest action wins.
	let gitResult = $state('');
	let gitResultIsError = $state(false);
	// Diverged pull: the user picks rebase or merge. Conflicted pull: the files
	// the aborted merge/rebase left unmerged.
	let pullChoice = $state(false);
	let pullConflicts = $state([]);
	let stageBusy = $state(false);

	// Diff viewer
	let diffData = $state(null);
	let diffLoading = $state(false);
	let diffFile = $state('');

	// Graph computation
	let graphData = $state([]);

	// Colors for graph lanes — the mainline is pink, side branches take the
	// rest of the PICO palette (app.css tokens; SVG paint accepts var()).
	const LANE_COLORS = [
		'var(--p-pink)', 'var(--p-blue)', 'var(--p-green)', 'var(--p-orange)',
		'var(--p-lav)', 'var(--p-yellow)', 'var(--p-peach)', 'var(--p-red)',
	];

	const ROW_HEIGHT = 32;
	const LANE_WIDTH = 16;
	const DOT_RADIUS = 4;

	// The parent owns the sub-tab choice; loading follows it. This also covers
	// the first render, because a repository switch remounts the component.
	$effect(() => {
		if (subTab === 'commits' && !commitsLoaded) loadCommits();
		if (subTab === 'branches' && !branchesLoaded) loadBranches();
		if (subTab === 'changes' && !changesLoaded) loadChanges();
	});

	// Append the repository selection to a git API path.
	function gitUrl(path, extra = '') {
		const base = `/api/projects/${encodeURIComponent(projectName)}/git/${path}`;
		if (!repoPath) return extra ? `${base}?${extra}` : base;
		return extra ? `${base}?${extra}&repo=${encodeURIComponent(repoPath)}` : `${base}?repo=${encodeURIComponent(repoPath)}`;
	}

	async function loadCommits() {
		commitsLoading = true;
		const res = await apiGet(gitUrl('log', 'limit=200'));
		if (res?.data) {
			commits = res.data.commits || [];
			commitsTotal = res.data.total || 0;
			graphData = computeGraph(commits);
		}
		commitsLoaded = true;
		commitsLoading = false;
	}

	async function loadBranches() {
		branchesLoading = true;
		const res = await apiGet(gitUrl('branches'));
		if (res?.data) {
			branches = res.data;
		}
		branchesLoaded = true;
		branchesLoading = false;
	}

	async function loadChanges() {
		changesLoading = true;
		const res = await apiGet(gitUrl('changes'));
		if (res?.data) {
			// Defensive: backend returns object now, but tolerate older array shape too.
			if (Array.isArray(res.data)) {
				changesData = { branch: '', upstream: '', ahead: 0, behind: 0, detached: false, files: [] };
			} else {
				changesData = {
					branch: res.data.branch || '',
					upstream: res.data.upstream || '',
					ahead: res.data.ahead || 0,
					behind: res.data.behind || 0,
					detached: !!res.data.detached,
					files: res.data.files || [],
				};
			}
		}
		changesLoaded = true;
		changesLoading = false;
	}

	async function stagePaths(paths) {
		if (!paths.length) return;
		stageBusy = true;
		await apiPost(gitUrl('stage'), { paths });
		stageBusy = false;
		await loadChanges();
	}

	async function unstagePaths(paths) {
		if (!paths.length) return;
		stageBusy = true;
		await apiPost(gitUrl('unstage'), { paths });
		stageBusy = false;
		await loadChanges();
	}

	async function doCommit() {
		const msg = commitMessage.trim();
		if (!msg) {
			commitError = 'Commit message required';
			return;
		}
		commitBusy = true;
		commitError = '';
		const res = await apiPost(gitUrl('commit'), {
			message: msg,
			signoff: commitSignoff,
		});
		commitBusy = false;
		if (res?.data?.hash) {
			commitMessage = '';
			// Refresh both panes — commit moves files out of staged and adds a row to the log.
			await loadChanges();
			await loadCommits();
		} else {
			commitError = res?.message || 'Commit failed';
		}
	}

	// After a push, fetch, or pull the remote-tracking refs or the branch moved;
	// reload the changes (ahead/behind) and the log (origin/* badges) together.
	async function refreshGitState() {
		await loadChanges();
		await loadCommits();
	}

	async function doPush() {
		pushBusy = true;
		gitResult = '';
		gitResultIsError = false;
		const body = {};
		// First-time push: set upstream when there isn't one yet.
		if (!changesData.upstream && changesData.branch && !changesData.detached) {
			body.set_upstream = true;
		}
		const res = await apiPost(gitUrl('push'), body);
		pushBusy = false;
		if (res?.data?.output !== undefined) {
			gitResult = $t('gitTab.pushed', { branch: res.data.branch, remote: res.data.remote });
			await refreshGitState();
		} else {
			gitResultIsError = true;
			gitResult = res?.message || $t('gitTab.pushFailed');
		}
	}

	async function doFetch() {
		fetchBusy = true;
		gitResult = '';
		gitResultIsError = false;
		const res = await apiPost(gitUrl('fetch'), {});
		fetchBusy = false;
		if (res?.success) {
			gitResult = $t('gitTab.fetched', { remote: res.data?.remote || 'origin' });
			await refreshGitState();
		} else {
			gitResultIsError = true;
			gitResult = res?.message || $t('gitTab.fetchFailed');
		}
	}

	// mode is 'ff-only', 'rebase', or 'merge' — the choice the diverged pull offers.
	async function doPull(mode) {
		pullBusy = true;
		gitResult = '';
		gitResultIsError = false;
		pullChoice = false;
		pullConflicts = [];
		const body = mode === 'ff-only' ? {} : { mode };
		const res = await apiPost(gitUrl('pull'), body);
		pullBusy = false;
		if (res?.success) {
			gitResult = $t('gitTab.pulled', { upstream: res.data?.upstream || '' });
			await refreshGitState();
		} else if (res?.diverged) {
			gitResultIsError = true;
			gitResult = $t('gitTab.diverged');
			pullChoice = true;
		} else if (Array.isArray(res?.conflicts)) {
			gitResultIsError = true;
			gitResult = $t('gitTab.conflicts');
			pullConflicts = res.conflicts;
		} else {
			gitResultIsError = true;
			gitResult = res?.message || $t('gitTab.pullFailed');
		}
	}

	const gitBusy = $derived(pushBusy || fetchBusy || pullBusy);
	const pullDisabledTitle = $derived(
		changesData.detached ? $t('gitTab.pullDetached') :
		!changesData.upstream ? $t('gitTab.pullNoUpstream') :
		$t('gitTab.pullTitle', { upstream: changesData.upstream })
	);
	const pushTitle = $derived(
		changesData.upstream ? $t('gitTab.pushTitle', { upstream: changesData.upstream }) : $t('gitTab.pushSetUpstream')
	);

	// porcelain v2 uses '.' (not ' ') to mean "unmodified on this side"
	function isStaged(f) {
		return f.index && f.index !== ' ' && f.index !== '.' && f.index !== '?';
	}
	function hasWorkTreeChange(f) {
		return f.work_tree && f.work_tree !== ' ' && f.work_tree !== '.';
	}
	function isUntracked(f) {
		return f.index === '?';
	}

	const statusName = {
		'M': 'Modified', 'A': 'Added', 'D': 'Deleted',
		'R': 'Renamed', 'C': 'Copied', 'U': 'Unmerged',
		'?': 'Untracked', '!': 'Ignored', ' ': '', '.': '',
	};
	function codeClass(ch) {
		if (ch === 'M') return 'modified';
		if (ch === 'A') return 'added';
		if (ch === 'D') return 'deleted';
		if (ch === 'R' || ch === 'C') return 'modified';
		if (ch === '?') return 'untracked';
		return '';
	}

	async function selectCommit(commit) {
		if (selectedCommit?.hash === commit.hash) {
			selectedCommit = null;
			commitDetail = null;
			diffData = null;
			diffFile = '';
			return;
		}
		selectedCommit = commit;
		detailLoading = true;
		diffData = null;
		diffFile = '';
		const res = await apiGet(gitUrl(`commits/${encodeURIComponent(commit.hash)}`));
		if (res?.data) {
			commitDetail = res.data;
		}
		detailLoading = false;
	}

	async function loadFileDiff(filePath) {
		if (diffFile === filePath) {
			// Toggle off
			diffData = null;
			diffFile = '';
			return;
		}
		diffFile = filePath;
		diffLoading = true;
		const res = await apiGet(
			gitUrl(`commits/${encodeURIComponent(selectedCommit.hash)}/diff`, `file=${encodeURIComponent(filePath)}`)
		);
		if (res?.data) {
			diffData = res.data;
		}
		diffLoading = false;
	}

	// Lane assignment algorithm for git graph
	function computeGraph(commits) {
		if (!commits.length) return [];

		const rows = [];
		// activeLanes: array of commit hashes that are "active" in each lane
		let activeLanes = [];

		for (let i = 0; i < commits.length; i++) {
			const commit = commits[i];
			const hash = commit.hash;
			const parents = commit.parents || [];

			// Lanes that carry a line into the top of this row: the previous
			// row leaves a pending parent hash in each of them, and draws a
			// line down to the bottom of that lane. Computed before this row
			// claims or frees a lane.
			const incoming = [];
			for (let l = 0; l < activeLanes.length; l++) {
				if (activeLanes[l] !== null) incoming.push(l);
			}

			// Find which lane this commit is in
			let lane = activeLanes.indexOf(hash);
			if (lane === -1) {
				// New commit not in any lane - assign to first empty or append
				lane = activeLanes.indexOf(null);
				if (lane === -1) {
					lane = activeLanes.length;
					activeLanes.push(hash);
				} else {
					activeLanes[lane] = hash;
				}
			}

			// Build connections: which lanes continue through this row
			const connections = [];

			// First, mark lanes that pass through (not this commit's lane)
			for (let l = 0; l < activeLanes.length; l++) {
				if (l !== lane && activeLanes[l] !== null && activeLanes[l] !== hash) {
					connections.push({ from: l, to: l, type: 'pass' });
				}
			}

			// Remove current commit from its lane
			activeLanes[lane] = null;

			// Place parents
			if (parents.length === 0) {
				// Root commit - lane ends
			} else if (parents.length === 1) {
				// Single parent
				const parentHash = parents[0];
				const existingLane = activeLanes.indexOf(parentHash);
				if (existingLane !== -1) {
					// Parent already in a lane - merge into it
					connections.push({ from: lane, to: existingLane, type: 'merge' });
				} else {
					// Put parent in same lane
					activeLanes[lane] = parentHash;
					connections.push({ from: lane, to: lane, type: 'direct' });
				}
			} else {
				// Merge commit - multiple parents
				for (let pi = 0; pi < parents.length; pi++) {
					const parentHash = parents[pi];
					const existingLane = activeLanes.indexOf(parentHash);
					if (existingLane !== -1) {
						connections.push({ from: lane, to: existingLane, type: 'merge' });
					} else if (pi === 0) {
						// First parent goes in same lane
						activeLanes[lane] = parentHash;
						connections.push({ from: lane, to: lane, type: 'direct' });
					} else {
						// Other parents get new lanes
						let newLane = activeLanes.indexOf(null);
						if (newLane === -1) {
							newLane = activeLanes.length;
							activeLanes.push(parentHash);
						} else {
							activeLanes[newLane] = parentHash;
						}
						connections.push({ from: lane, to: newLane, type: 'branch' });
					}
				}
			}

			// Trim trailing nulls
			while (activeLanes.length > 0 && activeLanes[activeLanes.length - 1] === null) {
				activeLanes.pop();
			}

			rows.push({
				lane,
				incoming,
				connections,
				maxLane: Math.max(activeLanes.length, lane + 1),
				commit,
			});
		}

		return rows;
	}

	function formatDate(dateStr) {
		const d = new Date(dateStr);
		const now = new Date();
		const diff = now - d;
		const mins = Math.floor(diff / 60000);
		const hours = Math.floor(diff / 3600000);
		const days = Math.floor(diff / 86400000);

		if (mins < 1) return 'just now';
		if (mins < 60) return `${mins}m ago`;
		if (hours < 24) return `${hours}h ago`;
		if (days < 30) return `${days}d ago`;

		return d.toLocaleDateString('ko-KR', { year: 'numeric', month: '2-digit', day: '2-digit' });
	}

	// Compute SVG graph width from rows
	function graphWidth(rows) {
		let max = 1;
		for (const r of rows) {
			if (r.maxLane > max) max = r.maxLane;
			if (r.lane + 1 > max) max = r.lane + 1;
		}
		return (max + 1) * LANE_WIDTH;
	}
</script>

	<!-- Sub-tabs -->
	<div class="sub-tabs">
		<button class="sub-tab" class:active={subTab === 'commits'}
			onclick={() => onSelectSubTab('commits')}>Commits</button>
		<button class="sub-tab" class:active={subTab === 'changes'}
			onclick={() => onSelectSubTab('changes')}>Changes</button>
		<button class="sub-tab" class:active={subTab === 'branches'}
			onclick={() => onSelectSubTab('branches')}>Branches</button>
		{#if subTab === 'commits' && commitsTotal > 0}
			<span class="commit-count mono">{commitsTotal} commits</span>
		{/if}
	</div>

	<!-- Commits sub-tab -->
	{#if subTab === 'commits'}
		<div class="commits-panel">
			{#if commitsLoading && !commitsLoaded}
				<p class="text-muted">Loading commits...</p>
			{:else if commits.length === 0}
				<p class="text-muted">No commits found</p>
			{:else}
				{@const gw = graphWidth(graphData)}
				<div class="commit-list-scroll">
					<div class="commit-list" style="position:relative;">
						{#each graphData as row}
							<!-- svelte-ignore a11y_click_events_have_key_events a11y_no_static_element_interactions -->
							<div class="commit-row" class:selected={selectedCommit?.hash === row.commit.hash}
								onclick={() => selectCommit(row.commit)}
								style="height:{ROW_HEIGHT}px;">
								<!-- Graph SVG -->
								<svg class="graph-svg" width={gw} height={ROW_HEIGHT}
									shape-rendering="crispEdges"
									style="min-width:{gw}px;">
									<!-- Connections -->
									{#each row.connections as conn}
										{#if conn.type === 'pass'}
											<line
												x1={conn.from * LANE_WIDTH + LANE_WIDTH / 2}
												y1="0"
												x2={conn.to * LANE_WIDTH + LANE_WIDTH / 2}
												y2={ROW_HEIGHT}
												stroke={LANE_COLORS[conn.to % LANE_COLORS.length]}
												stroke-width="2"
											/>
										{:else if conn.type === 'direct'}
											<line
												x1={conn.from * LANE_WIDTH + LANE_WIDTH / 2}
												y1={ROW_HEIGHT / 2}
												x2={conn.to * LANE_WIDTH + LANE_WIDTH / 2}
												y2={ROW_HEIGHT}
												stroke={LANE_COLORS[conn.to % LANE_COLORS.length]}
												stroke-width="2"
											/>
										{:else if conn.type === 'merge' || conn.type === 'branch'}
											<path
												d="M {conn.from * LANE_WIDTH + LANE_WIDTH / 2} {ROW_HEIGHT / 2}
												   C {conn.from * LANE_WIDTH + LANE_WIDTH / 2} {ROW_HEIGHT * 0.8},
												     {conn.to * LANE_WIDTH + LANE_WIDTH / 2} {ROW_HEIGHT * 0.7},
												     {conn.to * LANE_WIDTH + LANE_WIDTH / 2} {ROW_HEIGHT}"
												fill="none"
												stroke={LANE_COLORS[conn.to % LANE_COLORS.length]}
												stroke-width="2"
											/>
										{/if}
									{/each}

									<!-- Vertical line from top to dot when a line enters this lane -->
									{#if row.incoming.includes(row.lane)}
										<line
											x1={row.lane * LANE_WIDTH + LANE_WIDTH / 2}
											y1="0"
											x2={row.lane * LANE_WIDTH + LANE_WIDTH / 2}
											y2={ROW_HEIGHT / 2}
											stroke={LANE_COLORS[row.lane % LANE_COLORS.length]}
											stroke-width="2"
										/>
									{/if}

									<!-- Commit node: a square in a black ring -->
									<rect
										x={row.lane * LANE_WIDTH + LANE_WIDTH / 2 - DOT_RADIUS}
										y={ROW_HEIGHT / 2 - DOT_RADIUS}
										width={DOT_RADIUS * 2}
										height={DOT_RADIUS * 2}
										fill={LANE_COLORS[row.lane % LANE_COLORS.length]}
										stroke="#000"
										stroke-width="2"
									/>
								</svg>

								<!-- Commit info -->
								<div class="commit-info">
									<span class="commit-hash mono">{row.commit.short_hash}</span>
									{#if row.commit.refs?.length}
										<span class="commit-refs">
											{#each row.commit.refs as ref}
												<span class="ref-badge" class:head={ref.includes('HEAD')}
													class:remote={ref.startsWith('origin/')}>{ref}</span>
											{/each}
										</span>
									{/if}
									<span class="commit-subject">{row.commit.subject}</span>
								</div>
								<div class="commit-meta">
									<span class="commit-author">{row.commit.author}</span>
									<span class="commit-date mono">{formatDate(row.commit.date)}</span>
								</div>
							</div>
						{/each}
					</div>
				</div>
			{/if}

			<!-- Detail panel -->
			{#if selectedCommit}
				<div class="detail-panel">
					<div class="detail-header">
						<span class="detail-title">Commit Detail</span>
						<button class="detail-close" onclick={() => { selectedCommit = null; commitDetail = null; diffData = null; diffFile = ''; }}>x</button>
					</div>
					{#if detailLoading}
						<p class="text-muted detail-loading">Loading...</p>
					{:else if commitDetail}
						<div class="detail-body">
							<div class="detail-info-row">
								<span class="detail-hash mono">{commitDetail.short_hash}</span>
								<span class="detail-author">{commitDetail.author} &lt;{commitDetail.email}&gt;</span>
								<span class="detail-date mono">{new Date(commitDetail.date).toLocaleString('ko-KR')}</span>
							</div>
							{#if commitDetail.refs?.length}
								<div class="detail-refs">
									{#each commitDetail.refs as ref}
										<span class="ref-badge" class:head={ref.includes('HEAD')}
											class:remote={ref.startsWith('origin/')}>{ref}</span>
									{/each}
								</div>
							{/if}
							<div class="detail-message">{commitDetail.body}</div>
							{#if commitDetail.files?.length}
								<div class="detail-files">
									<span class="files-header">Files ({commitDetail.files.length})</span>
									{#each commitDetail.files as f}
										<!-- svelte-ignore a11y_click_events_have_key_events a11y_no_static_element_interactions -->
										<div class="file-row clickable" class:file-active={diffFile === f.path}
											onclick={() => loadFileDiff(f.path)}>
											<span class="file-path mono">{f.path}</span>
											<span class="file-stat">
												{#if f.additions > 0}<span class="stat-add">+{f.additions}</span>{/if}
												{#if f.deletions > 0}<span class="stat-del">-{f.deletions}</span>{/if}
											</span>
										</div>
										<!-- Inline diff below the selected file -->
										{#if diffFile === f.path}
											<DiffView diff={diffData} loading={diffLoading} />
										{/if}
									{/each}
								</div>
							{/if}
						</div>
					{/if}
				</div>
			{/if}
		</div>
	{/if}

	<!-- Changes sub-tab -->
	{#if subTab === 'changes'}
		{@const stagedFiles = changesData.files.filter(isStaged)}
		{@const unstagedFiles = changesData.files.filter(f => hasWorkTreeChange(f) || isUntracked(f))}
		{@const stagedPaths = stagedFiles.map(f => f.path)}
		{@const unstagedPaths = unstagedFiles.map(f => f.path)}
		<div class="changes-panel">

			<!-- Branch banner with fetch/pull/push -->
			<div class="branch-banner">
				<div class="branch-banner-info">
					{#if changesData.detached}
						<span class="branch-name mono">(detached HEAD)</span>
					{:else if changesData.branch}
						<span class="branch-name mono">{changesData.branch}</span>
						{#if changesData.upstream}
							<span class="branch-upstream mono">→ {changesData.upstream}</span>
						{:else}
							<span class="branch-upstream-none">no upstream</span>
						{/if}
						{#if changesData.ahead > 0}
							<span class="branch-counter ahead">↑{changesData.ahead}</span>
						{/if}
						{#if changesData.behind > 0}
							<span class="branch-counter behind">↓{changesData.behind}</span>
						{/if}
					{:else}
						<span class="text-muted">—</span>
					{/if}
				</div>
				<div class="branch-banner-actions">
					{#if gitResult}
						<span class="push-result" class:error={gitResultIsError}>{gitResult}</span>
					{/if}
					{#if pullChoice}
						<button class="btn-action"
							onclick={() => doPull('rebase')}
							disabled={gitBusy}
							title={$t('gitTab.rebaseTitle')}>
							{$t('gitTab.rebase')}
						</button>
						<button class="btn-action"
							onclick={() => doPull('merge')}
							disabled={gitBusy}
							title={$t('gitTab.mergeTitle')}>
							{$t('gitTab.merge')}
						</button>
					{/if}
					<button class="btn-action"
						onclick={doFetch}
						disabled={gitBusy}
						title={$t('gitTab.fetchTitle')}>
						{fetchBusy ? $t('gitTab.fetching') : $t('gitTab.fetch')}
					</button>
					<button class="btn-action"
						onclick={() => doPull('ff-only')}
						disabled={gitBusy || changesData.detached || !changesData.branch || !changesData.upstream}
						title={pullDisabledTitle}>
						{pullBusy ? $t('gitTab.pulling') : $t('gitTab.pull')}
					</button>
					<button class="btn-action"
						onclick={doPush}
						disabled={gitBusy || changesData.detached || !changesData.branch}
						title={pushTitle}>
						{pushBusy ? $t('gitTab.pushing') : $t('gitTab.push')}
					</button>
				</div>
			</div>

			{#if pullConflicts.length}
				<div class="pull-conflicts">
					<div class="pull-conflicts-title">{$t('gitTab.conflictFiles', { count: pullConflicts.length })}</div>
					{#each pullConflicts as file}
						<div class="pull-conflict-file mono">{file}</div>
					{/each}
				</div>
			{/if}

			{#if changesLoading && !changesLoaded}
				<p class="text-muted">Loading changes...</p>
			{:else if changesData.files.length === 0}
				<p class="text-muted">Working directory clean</p>
			{:else}
				<div class="changes-sections">
					<!-- Staged section -->
					<div class="changes-section">
						<div class="changes-section-header">
							<span class="section-label">Staged ({stagedFiles.length})</span>
							{#if stagedFiles.length > 0}
								<button class="btn-mini"
									disabled={stageBusy}
									onclick={() => unstagePaths(stagedPaths)}>Unstage all</button>
							{/if}
						</div>
						{#if stagedFiles.length === 0}
							<div class="changes-empty">Nothing staged</div>
						{:else}
							{#each stagedFiles as f}
								<div class="change-row">
									<span class="change-status {codeClass(f.index)}" title={statusName[f.index] || f.index}>{f.index}</span>
									<span class="change-path mono">{f.path}</span>
									<button class="btn-mini ghost"
										disabled={stageBusy}
										onclick={() => unstagePaths([f.path])}
										title="Unstage">−</button>
								</div>
							{/each}
						{/if}
					</div>

					<!-- Unstaged + untracked section -->
					<div class="changes-section">
						<div class="changes-section-header">
							<span class="section-label">Changes ({unstagedFiles.length})</span>
							{#if unstagedFiles.length > 0}
								<button class="btn-mini"
									disabled={stageBusy}
									onclick={() => stagePaths(unstagedPaths)}>Stage all</button>
							{/if}
						</div>
						{#if unstagedFiles.length === 0}
							<div class="changes-empty">No unstaged changes</div>
						{:else}
							{#each unstagedFiles as f}
								<div class="change-row">
									<span class="change-status {codeClass(isUntracked(f) ? '?' : f.work_tree)}"
										title={statusName[isUntracked(f) ? '?' : f.work_tree] || f.work_tree}>{isUntracked(f) ? '?' : f.work_tree}</span>
									<span class="change-path mono">{f.path}</span>
									<button class="btn-mini ghost"
										disabled={stageBusy}
										onclick={() => stagePaths([f.path])}
										title="Stage">+</button>
								</div>
							{/each}
						{/if}
					</div>
				</div>
			{/if}

			<!-- Commit form -->
			<div class="commit-form">
				<textarea class="commit-textarea mono"
					placeholder={stagedFiles.length === 0 ? 'Stage files first to commit' : 'Commit message (first line = subject)'}
					bind:value={commitMessage}
					disabled={commitBusy || stagedFiles.length === 0}
					rows="3"></textarea>
				<div class="commit-form-actions">
					<label class="commit-option">
						<input type="checkbox" bind:checked={commitSignoff} disabled={commitBusy} />
						Signed-off-by
					</label>
					{#if commitError}
						<span class="commit-error">{commitError}</span>
					{/if}
					<button class="btn-action primary"
						onclick={doCommit}
						disabled={commitBusy || stagedFiles.length === 0 || !commitMessage.trim()}>
						{commitBusy ? 'Committing…' : `Commit ${stagedFiles.length || ''}`}
					</button>
				</div>
			</div>
		</div>
	{/if}

	<!-- Branches sub-tab -->
	{#if subTab === 'branches'}
		<div class="branches-panel">
			{#if branchesLoading && !branchesLoaded}
				<p class="text-muted">Loading branches...</p>
			{:else if branches.length === 0}
				<p class="text-muted">No branches found</p>
			{:else}
				{@const localBranches = branches.filter(b => !b.is_remote)}
				{@const remoteBranches = branches.filter(b => b.is_remote)}
				<div class="branch-sections">
					{#if localBranches.length > 0}
						<div class="branch-section">
							<span class="section-label">Local</span>
							{#each localBranches as b}
								<div class="branch-row" class:current={b.is_current}>
									{#if b.is_current}<span class="current-marker">*</span>{/if}
									<span class="branch-name mono">{b.name}</span>
									<span class="branch-head mono">{b.head}</span>
								</div>
							{/each}
						</div>
					{/if}
					{#if remoteBranches.length > 0}
						<div class="branch-section">
							<span class="section-label">Remote</span>
							{#each remoteBranches as b}
								<div class="branch-row">
									<span class="branch-name mono">{b.name}</span>
									<span class="branch-head mono">{b.head}</span>
								</div>
							{/each}
						</div>
					{/if}
				</div>
			{/if}
		</div>
	{/if}

<style>
	.text-muted {
		color: var(--text-secondary);
		padding: 16px;
		font-size: var(--fs-sm);
	}

	.mono {
		font-family: var(--font-mono), monospace;
	}

	/* Sub-tabs */
	.sub-tabs {
		display: flex;
		align-items: center;
		gap: 0;
		border-bottom: 1px solid var(--border);
		flex-shrink: 0;
		padding: 0 4px;
	}

	.sub-tab {
		background: none;
		border: none;
		color: var(--text-secondary);
		font-size: var(--fs-xs);
		padding: 6px 12px;
		cursor: pointer;
		border-bottom: 2px solid transparent;
		transition: color 0.15s, border-color 0.15s;
	}

	.sub-tab:hover {
		color: var(--text-primary);
	}

	.sub-tab.active {
		color: var(--accent);
		border-bottom-color: var(--accent);
	}

	.commit-count {
		margin-left: auto;
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
		padding-right: 8px;
	}

	/* Commits panel */
	.commits-panel {
		flex: 1;
		min-height: 0;
		display: flex;
		flex-direction: column;
		overflow: hidden;
	}

	.commit-list-scroll {
		flex: 1;
		min-height: 0;
		overflow-y: auto;
	}

	.commit-list {
		display: flex;
		flex-direction: column;
	}

	.commit-row {
		display: flex;
		align-items: center;
		gap: 8px;
		padding: 0 8px;
		cursor: pointer;
		border-bottom: 1px solid transparent;
		transition: background 0.1s;
	}

	.commit-row:hover {
		background: var(--bg-hover);
	}

	.commit-row.selected {
		background: var(--accent-soft);
		border-bottom-color: transparent;
		box-shadow: inset 2px 0 0 var(--accent);
	}

	.graph-svg {
		flex-shrink: 0;
	}

	.commit-info {
		display: flex;
		align-items: center;
		gap: 6px;
		flex: 1;
		min-width: 0;
		overflow: hidden;
	}

	.commit-hash {
		font-size: var(--fs-xs);
		color: var(--text-tertiary);
		flex-shrink: 0;
	}

	.commit-row:hover .commit-hash,
	.commit-row.selected .commit-hash {
		color: var(--accent);
	}

	.commit-refs {
		display: flex;
		gap: 4px;
		flex-shrink: 0;
	}

	.ref-badge {
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		line-height: 16px;
		padding: 0 7px;
		border-radius: 0;
		background: var(--well);
		color: var(--text-secondary);
		border: 1px solid var(--border);
		white-space: nowrap;
	}

	.ref-badge.head {
		background: var(--accent-soft);
		color: var(--accent);
		border-color: var(--accent-line);
	}

	.ref-badge.remote {
		background: var(--live-soft);
		color: var(--live);
		border-color: var(--live-line);
	}

	.commit-subject {
		font-size: var(--fs-sm);
		color: var(--text-primary);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		min-width: 0;
	}

	.commit-meta {
		display: flex;
		align-items: center;
		gap: 12px;
		flex-shrink: 0;
		padding-right: 4px;
	}

	.commit-author {
		font-size: var(--fs-xs);
		color: var(--text-secondary);
		white-space: nowrap;
	}

	.commit-date {
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
		white-space: nowrap;
	}

	/* Detail panel */
	.detail-panel {
		flex-shrink: 0;
		border-top: 1px solid var(--border);
		max-height: 40%;
		overflow-y: auto;
		background: var(--bg-secondary);
	}

	.detail-header {
		display: flex;
		align-items: center;
		justify-content: space-between;
		padding: 6px 12px;
		border-bottom: 1px solid var(--border);
		flex-shrink: 0;
	}

	.detail-title {
		font-size: var(--fs-xs);
		font-weight: 600;
		color: var(--text-secondary);
	}

	.detail-close {
		background: none;
		border: none;
		color: var(--text-secondary);
		cursor: pointer;
		font-size: var(--fs-base);
		padding: 0 4px;
		line-height: 1;
	}

	.detail-close:hover {
		color: var(--text-primary);
	}

	.detail-loading {
		padding: 12px;
	}

	.detail-body {
		padding: 10px 12px;
	}

	.detail-info-row {
		display: flex;
		align-items: center;
		gap: 12px;
		flex-wrap: wrap;
		margin-bottom: 6px;
	}

	.detail-hash {
		font-size: var(--fs-sm);
		color: var(--accent);
		font-weight: 600;
	}

	.detail-author {
		font-size: var(--fs-xs);
		color: var(--text-secondary);
	}

	.detail-date {
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
	}

	.detail-refs {
		display: flex;
		gap: 4px;
		margin-bottom: 6px;
	}

	.detail-message {
		font-size: var(--fs-sm);
		color: var(--text-primary);
		line-height: 1.5;
		padding: 8px 0;
		white-space: pre-wrap;
		word-break: break-word;
	}

	.detail-files {
		border-top: 1px solid var(--border);
		padding-top: 8px;
	}

	.files-header {
		font-size: var(--fs-2xs);
		font-weight: 600;
		color: var(--text-secondary);
		margin-bottom: 4px;
		display: block;
	}

	.file-row {
		display: flex;
		align-items: center;
		justify-content: space-between;
		padding: 2px 0;
		font-size: var(--fs-xs);
	}

	.file-row.clickable {
		cursor: pointer;
		padding: 3px 4px;
		border-radius: 0;
		transition: background 0.1s;
	}

	.file-row.clickable:hover {
		background: var(--bg-tertiary);
	}

	.file-row.file-active {
		background: var(--bg-tertiary);
	}

	.file-path {
		color: var(--text-primary);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		min-width: 0;
		flex: 1;
	}

	.file-stat {
		flex-shrink: 0;
		display: flex;
		gap: 6px;
		margin-left: 12px;
	}

	.stat-add {
		color: var(--success);
		font-size: var(--fs-2xs);
		font-family: var(--font-mono), monospace;
	}

	.stat-del {
		color: var(--danger-text);
		font-size: var(--fs-2xs);
		font-family: var(--font-mono), monospace;
	}

	/* Changes panel */
	.changes-panel {
		flex: 1;
		min-height: 0;
		display: flex;
		flex-direction: column;
		overflow: hidden;
	}

	.branch-banner {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 12px;
		padding: 6px 12px;
		border-bottom: 1px solid var(--border);
		flex-shrink: 0;
		flex-wrap: wrap;
	}

	.branch-banner-info {
		display: flex;
		align-items: center;
		gap: 8px;
		flex-wrap: wrap;
		min-width: 0;
	}

	.branch-banner-actions {
		display: flex;
		align-items: center;
		gap: 8px;
		flex-shrink: 0;
	}

	.branch-upstream {
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
	}

	.branch-upstream-none {
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
		font-style: normal;
	}

	.branch-counter {
		font-size: var(--fs-2xs);
		font-family: var(--font-mono), monospace;
		padding: 1px 6px;
		border-radius: 0;
		font-weight: 600;
	}

	.branch-counter.ahead {
		background: var(--success-soft);
		color: var(--success);
	}

	.branch-counter.behind {
		background: var(--danger-soft);
		color: var(--danger-text);
	}

	.push-result {
		font-size: var(--fs-2xs);
		color: var(--success);
	}

	.push-result.error {
		color: var(--danger-text);
	}

	.pull-conflicts {
		border: 1px solid var(--danger-text);
		padding: 8px 10px;
		margin-bottom: 8px;
	}

	.pull-conflicts-title {
		font-size: var(--fs-2xs);
		color: var(--danger-text);
		margin-bottom: 4px;
	}

	.pull-conflict-file {
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
	}

	.changes-sections {
		flex: 1;
		min-height: 0;
		overflow-y: auto;
		display: flex;
		flex-direction: column;
		gap: 12px;
		padding: 8px 0;
	}

	.changes-section {
		display: flex;
		flex-direction: column;
	}

	.changes-section-header {
		display: flex;
		align-items: center;
		justify-content: space-between;
		padding: 4px 12px;
	}

	.changes-empty {
		padding: 4px 12px 8px 36px;
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
		font-style: normal;
	}

	.change-row {
		display: flex;
		align-items: center;
		gap: 10px;
		padding: 3px 12px;
		font-size: var(--fs-sm);
	}

	.change-row:hover {
		background: var(--bg-tertiary);
	}

	.change-status {
		font-size: var(--fs-2xs);
		font-weight: 700;
		font-family: var(--font-mono), monospace;
		width: 18px;
		text-align: center;
		flex-shrink: 0;
	}

	.change-status.modified { color: var(--warning); }
	.change-status.added { color: var(--success); }
	.change-status.deleted { color: var(--danger-text); }
	.change-status.untracked { color: var(--text-secondary); }

	.change-path {
		color: var(--text-primary);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		min-width: 0;
		flex: 1;
	}

	.commit-form {
		flex-shrink: 0;
		border-top: 1px solid var(--border);
		padding: 8px 12px;
		display: flex;
		flex-direction: column;
		gap: 6px;
		background: var(--bg-secondary);
	}

	.commit-textarea {
		width: 100%;
		resize: vertical;
		min-height: 56px;
		padding: 6px 8px;
		background: var(--bg-primary);
		color: var(--text-primary);
		border: 1px solid var(--border);
		border-radius: 0;
		font-size: var(--fs-xs);
		line-height: 1.4;
		font-family: var(--font-mono), monospace;
		box-sizing: border-box;
	}

	.commit-textarea:disabled {
		opacity: 0.6;
		cursor: not-allowed;
	}

	.commit-form-actions {
		display: flex;
		align-items: center;
		gap: 12px;
		flex-wrap: wrap;
	}

	.commit-option {
		display: flex;
		align-items: center;
		gap: 4px;
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
	}

	.commit-error {
		font-size: var(--fs-2xs);
		color: var(--danger-text);
		flex: 1;
		min-width: 0;
	}

	.btn-action {
		background: var(--bg-tertiary);
		color: var(--text-primary);
		border: 1px solid var(--border);
		border-radius: 0;
		padding: 4px 10px;
		font-size: var(--fs-xs);
		cursor: pointer;
		transition: background 0.1s, color 0.1s;
		margin-left: auto;
	}

	.btn-action:hover:not(:disabled) {
		background: var(--accent);
		color: #000;
	}

	.btn-action.primary {
		background: var(--accent);
		color: #000;
		border-color: var(--accent);
	}

	.btn-action.primary:hover:not(:disabled) {
		background: var(--accent-hover);
	}

	.btn-action:disabled {
		opacity: 0.5;
		cursor: not-allowed;
	}

	.btn-mini {
		background: transparent;
		color: var(--text-secondary);
		border: 1px solid var(--border);
		border-radius: 0;
		padding: 1px 6px;
		font-size: var(--fs-2xs);
		cursor: pointer;
		flex-shrink: 0;
	}

	.btn-mini:hover:not(:disabled) {
		color: var(--text-primary);
		background: var(--bg-tertiary);
	}

	.btn-mini.ghost {
		border-color: transparent;
		opacity: 0.6;
	}

	.btn-mini.ghost:hover:not(:disabled) {
		opacity: 1;
		border-color: var(--border);
	}

	.btn-mini:disabled {
		opacity: 0.4;
		cursor: not-allowed;
	}

	/* Branches panel */
	.branches-panel {
		flex: 1;
		min-height: 0;
		overflow-y: auto;
		padding: 8px 0;
	}

	.branch-sections {
		display: flex;
		flex-direction: column;
		gap: 12px;
	}

	.branch-section {
		display: flex;
		flex-direction: column;
	}

	.section-label {
		font-size: var(--fs-2xs);
		font-weight: 600;
		color: var(--text-secondary);
		text-transform: uppercase;
		padding: 4px 12px;
		letter-spacing: 1px;
	}

	.branch-row {
		display: flex;
		align-items: center;
		gap: 8px;
		padding: 4px 12px;
		font-size: var(--fs-sm);
	}

	.branch-row:hover {
		background: var(--bg-tertiary);
	}

	.branch-row.current {
		background: var(--bg-tertiary);
	}

	.current-marker {
		color: var(--accent);
		font-weight: 700;
		flex-shrink: 0;
		width: 10px;
	}

	.branch-name {
		color: var(--text-primary);
	}

	.branch-head {
		font-size: var(--fs-2xs);
		color: var(--text-secondary);
		margin-left: auto;
	}

	/* Mobile */
	@media (max-width: 768px) {
		.commit-meta {
			display: none;
		}

		.commit-info {
			gap: 4px;
		}

		.sub-tab {
			padding: 6px 8px;
			font-size: var(--fs-2xs);
		}
	}
</style>
