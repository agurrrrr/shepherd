<script>
	import { goto } from '$app/navigation';
	import { page } from '$app/stores';
	import { apiGet } from '$lib/api.js';
	import { t } from '$lib/i18n/index.js';
	import GitRepoPanel from './GitRepoPanel.svelte';

	let { projectName = '' } = $props();

	// Sub-tab selection lives here so it survives a repository switch; the
	// per-repository state lives in GitRepoPanel, which remounts on the key
	// below and therefore drops every piece of the previous repository's state
	// and ignores its in-flight responses.
	let subTab = $state('commits');

	// Repository selection — the project folder may be a plain folder holding
	// several repositories; "" means the project folder itself.
	let repos = $state([]);
	let reposLoaded = $state(false);
	let selectedRepo = $state('');
	const noRepos = $derived(reposLoaded && repos.length === 0);

	$effect(() => {
		if (projectName) {
			initRepos();
		}
	});

	// Load the repository list and keep the URL's choice when it still exists.
	async function initRepos() {
		reposLoaded = false;
		const res = await apiGet(`/api/projects/${encodeURIComponent(projectName)}/git/repos`);
		repos = res?.data || [];
		const wanted = $page.url.searchParams.get('repo') || '';
		if (repos.length > 1) {
			selectedRepo = repos.some((r) => r.path === wanted) ? wanted : repos[0].path;
		} else {
			selectedRepo = repos.length === 1 ? repos[0].path : '';
		}
		reposLoaded = true;
	}

	function selectRepo(path) {
		if (path === selectedRepo) return;
		selectedRepo = path;
		syncRepoUrl();
	}

	// Keep the selection in the URL like the route's tab sync (#622 pattern:
	// copy the current query and touch only our key).
	function syncRepoUrl() {
		if (typeof window === 'undefined') return;
		const qs = new URLSearchParams($page.url.searchParams);
		if (selectedRepo) qs.set('repo', selectedRepo);
		else qs.delete('repo');
		const query = qs.toString();
		goto(query ? `${$page.url.pathname}?${query}` : $page.url.pathname, {
			replaceState: true,
			noScroll: true,
			keepFocus: true
		});
	}
</script>

<div class="git-container">
	{#if noRepos}
		<p class="text-muted git-empty-repos">{$t('gitTab.noRepos')}</p>
	{:else if reposLoaded}
		{#if repos.length > 1}
			<div class="repo-bar">
				<span class="repo-bar-label">{$t('gitTab.repository')}</span>
				{#each repos as r (r.path)}
					<button class="repo-btn" class:active={r.path === selectedRepo}
						onclick={() => selectRepo(r.path)}>{r.path}</button>
				{/each}
			</div>
		{/if}
		{#key `${projectName}\u0000${selectedRepo}`}
			<GitRepoPanel {projectName} repoPath={selectedRepo} {subTab} onSelectSubTab={(tab) => (subTab = tab)} />
		{/key}
	{/if}
</div>

<style>
	.git-container {
		display: flex;
		flex-direction: column;
		height: 100%;
		overflow: hidden;
	}

	.text-muted {
		color: var(--text-secondary);
		padding: 16px;
		font-size: var(--fs-sm);
	}

	/* Repository picker — shown only when the project folder holds several repositories */
	.repo-bar {
		display: flex;
		align-items: center;
		gap: 4px;
		flex-shrink: 0;
		padding: 6px 8px 0;
		flex-wrap: wrap;
	}

	.repo-bar-label {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
		text-transform: uppercase;
		letter-spacing: var(--tracking-caps);
		margin-right: 4px;
	}

	.repo-btn {
		background: var(--btn-bg);
		border: none;
		color: var(--text-secondary);
		font-family: var(--font-mono), monospace;
		font-size: var(--fs-2xs);
		padding: 4px 10px;
		cursor: pointer;
		box-shadow: var(--px-bevel-btn);
	}

	.repo-btn:hover {
		background: var(--btn-hover);
		color: var(--text-primary);
	}

	.repo-btn.active {
		background: var(--accent);
		color: var(--accent-ink);
	}

	.git-empty-repos {
		padding: 24px 16px;
	}
</style>