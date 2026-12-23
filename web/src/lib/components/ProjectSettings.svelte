<script>
	import Icon from './Icon.svelte';
	import { onMount } from 'svelte';
	import { apiGet, apiPatch, apiPost, apiPut } from '$lib/api.js';
	import { t } from '$lib/i18n/index.js';
	import { parallelismOptions, unmergedThreads } from '$lib/mergeActions.js';
	import { formatDateTime } from '$lib/shepherdFormat.js';

	// The sheep rename/candidate UI moved to SheepManager (#11): sheep are no
	// longer attached to a project, so renaming lives in the sheep pool screen.
	let { projectName } = $props();

	let mcpServers = $state([]);
	let loaded = $state(false);
	let saving = $state(false);
	let saveMsg = $state('');
	let parallelism = $state(1);

	// Parallelism (#22): the select holds the pending value, `parallelism` the
	// saved one. The server owns validation; a refusal (e.g. unmerged
	// conversations block lowering to 1) shows its reason plus links to the
	// threads that block it.
	let parallelSelected = $state(1);
	let parallelSupported = $state(true);
	let parallelUnsupportedReason = $state('');
	let parallelMax = $state(1);
	let repositories = $state([]);
	let parallelSaving = $state(false);
	let parallelMsg = $state('');
	let parallelMsgError = $state(false);
	let blockingThreads = $state([]);
	let parallelOptions = $derived(parallelismOptions(parallelMax));

	let steps = $state([]);
	let savingSetup = $state(false);
	let setupMsg = $state('');

	let worktrees = $state([]);
	let pruning = $state(false);
	let pruneMsg = $state('');

	// Track per-server enabled state locally
	let serverEnabled = $state({});

	async function loadSettings() {
		const encoded = encodeURIComponent(projectName);
		const [mcpRes, projectRes, worktreeRes] = await Promise.all([
			apiGet(`/api/projects/${encoded}/mcp-servers`),
			apiGet(`/api/projects/${encoded}`),
			apiGet(`/api/projects/${encoded}/worktrees`)
		]);
		if (worktreeRes?.data) {
			worktrees = worktreeRes.data;
		}
		if (mcpRes?.data) {
			mcpServers = mcpRes.data;
			const enabled = {};
			for (const srv of mcpRes.data) {
				enabled[srv.name] = srv.project_enabled;
			}
			serverEnabled = enabled;
		}
		if (projectRes?.data) {
			parallelism = projectRes.data.parallelism ?? 1;
			parallelSelected = parallelism;
			parallelSupported = projectRes.data.parallel_supported !== false;
			parallelUnsupportedReason = projectRes.data.parallel_unsupported_reason || '';
			parallelMax = projectRes.data.parallelism_max || 1;
			repositories = projectRes.data.repositories || [];
			const list = projectRes.data.worktree_setup || [];
			steps = list.map((step) => ({
				kind: step.kind || 'copy',
				path: step.path || '',
				command: step.command || '',
				timeout_seconds: step.timeout_seconds || 0
			}));
		}
		loaded = true;
	}

	function toggleServer(name) {
		serverEnabled = { ...serverEnabled, [name]: !serverEnabled[name] };
	}

	async function saveSettings() {
		saving = true;
		saveMsg = '';

		const body = {};
		for (const srv of mcpServers) {
			body[srv.name] = { enabled: serverEnabled[srv.name] };
		}

		const res = await apiPut(`/api/projects/${encodeURIComponent(projectName)}/mcp-servers`, body);
		if (res?.success || res?.data) {
			saveMsg = $t('projectSettings.saved');
		} else {
			saveMsg = $t('projectSettings.saveFailed', { message: res?.message || '' });
		}
		saving = false;
		setTimeout(() => { saveMsg = ''; }, 3000);
	}

	function addStep() {
		steps = [...steps, { kind: 'copy', path: '', command: '', timeout_seconds: 0 }];
	}

	function removeStep(index) {
		steps = steps.filter((_, i) => i !== index);
	}

	function moveStep(index, delta) {
		const target = index + delta;
		if (target < 0 || target >= steps.length) return;
		const next = [...steps];
		const [item] = next.splice(index, 1);
		next.splice(target, 0, item);
		steps = next;
	}

	function updateStep(index, field, value) {
		steps = steps.map((step, i) => (i === index ? { ...step, [field]: value } : step));
	}

	function setupPayload() {
		return steps.map((step) => {
			if (step.kind === 'run') {
				const out = { kind: 'run', command: step.command };
				if (step.timeout_seconds > 0) out.timeout_seconds = step.timeout_seconds;
				return out;
			}
			return { kind: step.kind, path: step.path };
		});
	}

	async function saveSetup() {
		savingSetup = true;
		setupMsg = '';
		const res = await apiPatch(`/api/projects/${encodeURIComponent(projectName)}`, {
			worktree_setup: setupPayload()
		});
		if (res?.success) {
			setupMsg = $t('projectSettings.saved');
		} else {
			setupMsg = $t('projectSettings.saveFailed', { message: res?.message || '' });
		}
		savingSetup = false;
		setTimeout(() => { setupMsg = ''; }, 4000);
	}

	function formatSize(bytes) {
		const n = Number(bytes) || 0;
		if (n < 1024) return `${n} B`;
		const units = ['KB', 'MB', 'GB', 'TB'];
		let value = n / 1024;
		let i = 0;
		while (value >= 1024 && i < units.length - 1) {
			value /= 1024;
			i++;
		}
		return `${value.toFixed(1)} ${units[i]}`;
	}

	async function reloadWorktrees() {
		const res = await apiGet(`/api/projects/${encodeURIComponent(projectName)}/worktrees`);
		if (res?.data) worktrees = res.data;
	}

	async function pruneWorktrees() {
		pruning = true;
		pruneMsg = '';
		const res = await apiPost(`/api/projects/${encodeURIComponent(projectName)}/worktrees/prune`, {});
		if (res?.success || res?.data) {
			const count = res?.data?.removed ?? 0;
			pruneMsg = $t('projectSettings.worktreeRemoved', { count });
			await reloadWorktrees();
		} else {
			pruneMsg = $t('projectSettings.worktreeCleanFailed', { message: res?.message || '' });
		}
		pruning = false;
		setTimeout(() => { pruneMsg = ''; }, 4000);
	}

	async function saveParallelism() {
		if (parallelSaving || parallelSelected === parallelism) return;
		parallelSaving = true;
		parallelMsg = '';
		parallelMsgError = false;
		blockingThreads = [];
		const res = await apiPatch(`/api/projects/${encodeURIComponent(projectName)}`, {
			parallelism: parallelSelected
		});
		if (res?.success) {
			parallelism = res.data?.parallelism ?? parallelSelected;
			parallelSelected = parallelism;
			parallelMsg = $t('projectSettings.parallelismSaved');
		} else {
			parallelMsgError = true;
			parallelMsg = res?.message || $t('projectSettings.saveFailed', { message: '' });
			const thRes = await apiGet(`/api/projects/${encodeURIComponent(projectName)}/threads`);
			if (thRes?.data) blockingThreads = unmergedThreads(thRes.data);
		}
		parallelSaving = false;
		setTimeout(() => { parallelMsg = ''; blockingThreads = []; }, 8000);
	}

	onMount(loadSettings);
</script>

<div class="project-settings">
	{#if !loaded}
		<p class="text-muted">{$t('projectSettings.loading')}</p>
	{:else}
		<div class="project-settings-section">
			<h4><Icon name="layers" size={15} /> {$t('projectSettings.parallelismTitle')}</h4>
			<p class="hint">{$t('projectSettings.parallelismHint')}</p>
			{#if !parallelSupported}
				<p class="parallel-unsupported" role="note">
					<Icon name="alert-triangle" size={13} />
					<span>{$t('projectSettings.parallelismUnsupported', { reason: parallelUnsupportedReason })}</span>
				</p>
			{:else if repositories.length > 0}
				<div class="parallel-bundle" role="note">
					<Icon name="folder" size={13} />
					<div>
						<p>{$t('projectSettings.bundleRepositories', { count: repositories.length, names: repositories.join(', ') })}</p>
						<p>{$t('projectSettings.bundleOutsideFiles')}</p>
					</div>
				</div>
			{/if}
			<div class="parallel-row">
				<label class="parallel-label" for="parallelism-select">{$t('projectSettings.parallelismValue')}</label>
				<select
					id="parallelism-select"
					class="input parallel-select"
					value={parallelSelected}
					onchange={(e) => { parallelSelected = Number(e.currentTarget.value); }}
					disabled={!parallelSupported || parallelSaving}
				>
					{#each parallelOptions as n}
						<option value={n}>{n}</option>
					{/each}
				</select>
				<button
					class="btn btn-primary"
					onclick={saveParallelism}
					disabled={!parallelSupported || parallelSaving || parallelSelected === parallelism}
				>
					{parallelSaving ? $t('common.saving') : $t('common.save')}
				</button>
				{#if parallelMsg}
					<span class="save-msg" class:error={parallelMsgError} role={parallelMsgError ? 'alert' : 'status'}>{parallelMsg}</span>
				{/if}
			</div>
			{#if blockingThreads.length > 0}
				<div class="parallel-blockers">
					<p class="hint">{$t('projectSettings.parallelismBlockedHint')}</p>
					<ul class="blocker-list">
						{#each blockingThreads as th (th.id)}
							<li>
								<span class="blocker-title">#{th.id} {th.title || th.kind}</span>
								<span class="badge badge-state">{th.merge_state}</span>
								{#if th.status === 'open'}
									<a class="blocker-link" href="/projects/{encodeURIComponent(projectName)}?thread={th.id}">{$t('projectSettings.parallelismOpenThread')}</a>
								{/if}
							</li>
						{/each}
					</ul>
				</div>
			{/if}
			{#if parallelSelected >= 2}
				<ul class="parallel-guidance">
					<li>{$t('projectSettings.parallelismGuideWorktree')}</li>
					<li>{$t('projectSettings.parallelismGuideUntracked')}</li>
					<li>{$t('projectSettings.parallelismGuideVisibility')}</li>
					<li>{$t('projectSettings.parallelismGuideLimits')}</li>
				</ul>
			{/if}
		</div>

		<div class="project-settings-section">
			<h4><Icon name="terminal" size={15} /> {$t('projectSettings.worktreeTitle')}</h4>
			<p class="hint">{$t('projectSettings.worktreeHint')}</p>
			{#if parallelism < 2}
				<p class="notice">{$t('projectSettings.parallelismNotice')}</p>
			{/if}
			<p class="hint">{$t('projectSettings.examples')}</p>

			{#if steps.length === 0}
				<p class="text-muted">{$t('projectSettings.empty')}</p>
			{:else}
				<div class="setup-list">
					{#each steps as step, index}
						<div class="setup-row">
							<span class="setup-index mono">{index + 1}</span>
							<select
								class="setup-kind"
								value={step.kind}
								onchange={(e) => updateStep(index, 'kind', e.currentTarget.value)}
								aria-label={$t('projectSettings.kind')}
							>
								<option value="copy">{$t('projectSettings.kindCopy')}</option>
								<option value="link">{$t('projectSettings.kindLink')}</option>
								<option value="run">{$t('projectSettings.kindRun')}</option>
							</select>
							{#if step.kind === 'run'}
								<input
									class="setup-value mono"
									type="text"
									value={step.command}
									oninput={(e) => updateStep(index, 'command', e.currentTarget.value)}
									placeholder={$t('projectSettings.commandPlaceholder')}
									aria-label={$t('projectSettings.command')}
								/>
							{:else}
								<input
									class="setup-value mono"
									type="text"
									value={step.path}
									oninput={(e) => updateStep(index, 'path', e.currentTarget.value)}
									placeholder={$t('projectSettings.pathPlaceholder')}
									aria-label={$t('projectSettings.path')}
								/>
							{/if}
							<button
								class="btn btn-icon"
								onclick={() => moveStep(index, -1)}
								disabled={index === 0}
								title={$t('projectSettings.moveUp')}
								aria-label={$t('projectSettings.moveUp')}
							><Icon name="chevron-up" size={14} /></button>
							<button
								class="btn btn-icon"
								onclick={() => moveStep(index, 1)}
								disabled={index === steps.length - 1}
								title={$t('projectSettings.moveDown')}
								aria-label={$t('projectSettings.moveDown')}
							><Icon name="chevron-down" size={14} /></button>
							<button
								class="btn btn-icon"
								onclick={() => removeStep(index)}
								title={$t('projectSettings.remove')}
								aria-label={$t('projectSettings.remove')}
							><Icon name="trash" size={14} /></button>
						</div>
					{/each}
				</div>
			{/if}

			<div class="project-settings-actions">
				<button class="btn" onclick={addStep}>
					<Icon name="plus" size={14} /> {$t('projectSettings.addStep')}
				</button>
				<button class="btn btn-primary" onclick={saveSetup} disabled={savingSetup}>
					{savingSetup ? $t('common.saving') : $t('common.save')}
				</button>
				{#if setupMsg}
					<span class="save-msg">{setupMsg}</span>
				{/if}
			</div>
		</div>

		<div class="project-settings-section">
			<h4><Icon name="folder" size={15} /> {$t('projectSettings.worktreesTitle')}</h4>
			<p class="hint">{$t('projectSettings.worktreesHint')}</p>
			{#if worktrees.length === 0}
				<p class="text-muted">{$t('projectSettings.worktreesEmpty')}</p>
			{:else}
				<div class="worktree-list">
					{#each worktrees as wt (wt.thread_id)}
						<div class="worktree-row">
							<div class="worktree-main">
								<span class="worktree-title">#{wt.thread_id} {wt.title || wt.kind}</span>
								<span class="badge badge-state">{wt.merge_state}</span>
							</div>
							<div class="worktree-meta">
								<span class="mono">{formatSize(wt.size_bytes)}</span>
								<span>{$t('projectSettings.worktreeLastActivity')}: {formatDateTime(wt.last_activity)}</span>
								<span class="worktree-path mono">{wt.path}</span>
							</div>
						</div>
					{/each}
				</div>
			{/if}
			<div class="project-settings-actions">
				<button class="btn" onclick={pruneWorktrees} disabled={pruning}>
					{pruning ? $t('projectSettings.worktreeCleaning') : $t('projectSettings.worktreeCleanNow')}
				</button>
				{#if pruneMsg}
					<span class="save-msg">{pruneMsg}</span>
				{/if}
			</div>
		</div>

		<div class="project-settings-section">
			<h4><Icon name="database" size={15} /> MCP Servers</h4>
			{#if mcpServers.length === 0}
				<p class="text-muted">No MCP servers configured. Register MCP servers in Settings → Embedded tab first.</p>
			{:else}
				<p class="hint">MCP servers are off by default. Toggle a server on to make it available for this project.</p>

				<div class="mcp-toggle-list">
					{#each mcpServers as srv}
						<div class="mcp-toggle-item" class:on={serverEnabled[srv.name]}>
							<div class="mcp-toggle-info">
								<span class="mcp-toggle-name">{srv.label || srv.name}</span>
								<code class="mcp-toggle-id">{srv.name}</code>
								<span class="badge badge-transport">{srv.transport}</span>
								{#if srv.description}
									<span class="mcp-toggle-desc">{srv.description}</span>
								{/if}
							</div>
							<div class="mcp-toggle-control">
								<span class="mcp-toggle-status mono">{serverEnabled[srv.name] ? 'ON' : 'OFF'}</span>
								<input
									type="checkbox"
									class="switch"
									checked={serverEnabled[srv.name]}
									onchange={() => toggleServer(srv.name)}
									aria-label={`${srv.label || srv.name} for this project`}
								/>
							</div>
						</div>
					{/each}
				</div>

				<div class="project-settings-actions">
					<button class="btn btn-primary" onclick={saveSettings} disabled={saving}>
						{saving ? 'Saving...' : 'Save'}
					</button>
					{#if saveMsg}
						<span class="save-msg">{saveMsg}</span>
					{/if}
				</div>
			{/if}
		</div>
	{/if}
</div>

<style>
	.text-muted { color: var(--text-secondary); }
	.hint {
		font-size: var(--fs-xs);
		color: var(--text-muted);
		margin: 4px 0 12px;
	}
	.notice {
		font-size: var(--fs-xs);
		color: var(--accent);
		margin: 4px 0 8px;
	}

	.project-settings-section {
		margin-bottom: 24px;
	}
	.project-settings-section h4 {
		display: flex;
		align-items: center;
		gap: 8px;
		margin: 0 0 4px;
		font-size: var(--fs-md);
		font-weight: var(--fw-semibold);
	}

	.project-settings-section h4 :global(svg) {
		color: var(--accent);
	}

	.setup-list {
		display: flex;
		flex-direction: column;
		gap: 8px;
		margin-bottom: 12px;
	}
	.setup-row {
		display: flex;
		align-items: center;
		gap: 8px;
		padding: 8px 10px;
		background: var(--bg-secondary);
		box-shadow: var(--px-ring), var(--px-bevel);
	}
	.setup-index {
		font-size: var(--fs-xs);
		color: var(--text-tertiary);
		min-width: 16px;
		text-align: center;
	}
	.setup-kind {
		width: 110px;
		flex-shrink: 0;
	}
	.setup-value {
		flex: 1;
		min-width: 0;
	}
	.btn-icon {
		padding: 4px 6px;
		display: inline-flex;
		align-items: center;
		justify-content: center;
	}

	.worktree-list {
		display: flex;
		flex-direction: column;
		gap: 8px;
		margin-bottom: 12px;
	}
	.worktree-row {
		padding: 8px 10px;
		background: var(--bg-secondary);
		box-shadow: var(--px-ring), var(--px-bevel);
	}
	.worktree-main {
		display: flex;
		align-items: center;
		gap: 8px;
	}
	.worktree-title {
		font-size: var(--fs-sm);
		font-weight: var(--fw-semibold);
	}
	.worktree-meta {
		display: flex;
		flex-wrap: wrap;
		gap: 12px;
		margin-top: 4px;
		font-size: var(--fs-xs);
		color: var(--text-secondary);
	}
	.worktree-path {
		color: var(--text-tertiary);
		word-break: break-all;
	}
	.badge-state {
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		text-transform: uppercase;
		padding: 0 6px;
		background: var(--well);
		color: var(--text-tertiary);
	}

	.mcp-toggle-list {
		display: flex;
		flex-direction: column;
		gap: 8px;
	}
	.mcp-toggle-item {
		display: flex;
		align-items: center;
		justify-content: space-between;
		padding: 12px 14px;
		background: var(--bg-secondary);
		border: 0;
		border-radius: 0;
		box-shadow: var(--px-ring), var(--px-bevel);
		gap: 12px;
	}
	.mcp-toggle-item:hover {
		border-color: var(--border-strong);
	}
	.mcp-toggle-item.on {
		border-color: var(--accent-line);
		background: linear-gradient(var(--accent-soft), var(--accent-soft)), var(--bg-secondary);
	}
	.mcp-toggle-info {
		display: flex;
		align-items: center;
		gap: 8px;
		flex-wrap: wrap;
		min-width: 0;
	}
	.mcp-toggle-name {
		font-size: var(--fs-sm);
		font-weight: var(--fw-semibold);
	}
	.mcp-toggle-id {
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		background: var(--well);
		border: 1px solid var(--border-subtle);
		padding: 0 7px;
		border-radius: 0;
		color: var(--text-secondary);
	}
	.mcp-toggle-desc {
		font-size: var(--fs-xs);
		color: var(--text-secondary);
	}
	.badge-transport {
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		font-weight: var(--fw-medium);
		letter-spacing: var(--tracking-caps);
		padding: 0 6px;
		border-radius: 0;
		background: var(--well);
		color: var(--text-tertiary);
		text-transform: uppercase;
	}

	.mcp-toggle-control {
		display: flex;
		align-items: center;
		gap: 8px;
		flex-shrink: 0;
	}
	.mcp-toggle-status {
		font-size: var(--fs-2xs);
		font-weight: var(--fw-medium);
		letter-spacing: var(--tracking-caps);
		color: var(--text-tertiary);
		min-width: 24px;
		text-align: center;
	}
	.on .mcp-toggle-status {
		color: var(--accent);
	}

	.project-settings-actions {
		display: flex;
		align-items: center;
		gap: 12px;
		margin-top: 16px;
	}
	.save-msg {
		font-size: var(--fs-sm);
		color: var(--text-secondary);
	}
	.save-msg.error {
		color: var(--danger-text);
	}

	.parallel-unsupported {
		display: flex;
		align-items: center;
		gap: 8px;
		font-size: var(--fs-xs);
		color: var(--warning);
		margin: 4px 0 10px;
	}

	.parallel-bundle {
		display: flex;
		align-items: flex-start;
		gap: 8px;
		margin: 4px 0 10px;
		padding: 8px 10px;
		font-size: var(--fs-xs);
		color: var(--text-secondary);
		background: var(--card-2);
		box-shadow: var(--px-ring);
	}

	.parallel-bundle :global(svg) {
		flex-shrink: 0;
		margin-top: 3px;
		color: var(--info);
	}

	.parallel-bundle p {
		margin: 0;
		overflow-wrap: anywhere;
	}

	.parallel-bundle p + p {
		margin-top: 4px;
	}

	.parallel-row {
		display: flex;
		align-items: center;
		flex-wrap: wrap;
		gap: 10px;
		margin-bottom: 8px;
	}

	.parallel-label {
		font-size: var(--fs-xs);
		color: var(--text-secondary);
	}

	.parallel-select {
		width: 90px;
	}

	.parallel-blockers {
		margin: 8px 0;
		padding: 8px 10px;
		background: var(--card-2);
		box-shadow: var(--px-ring);
	}

	.blocker-list {
		margin: 0;
		padding: 0;
		list-style: none;
		display: flex;
		flex-direction: column;
		gap: 6px;
		font-size: var(--fs-xs);
	}

	.blocker-list li {
		display: flex;
		align-items: center;
		gap: 8px;
		min-width: 0;
	}

	.blocker-title {
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.blocker-link {
		font-size: var(--fs-xs);
		white-space: nowrap;
	}

	.parallel-guidance {
		margin: 8px 0 0;
		padding-left: 18px;
		font-size: var(--fs-xs);
		color: var(--text-secondary);
		display: flex;
		flex-direction: column;
		gap: 4px;
	}

</style>
