<script>
	import { onMount, onDestroy } from 'svelte';
	import { apiGet, apiPost, apiPatch, apiDelete } from '$lib/api.js';
	import { onSSE } from '$lib/sse.js';
	import { optionsWithCurrent } from '$lib/modelOptions.js';
	import { t, translate } from '$lib/i18n/index.js';
	import StatusBadge from './StatusBadge.svelte';
	import EmptyState from './EmptyState.svelte';
	import Icon from './Icon.svelte';

	// Sheep pool management (#11). Shared by the /sheep route and the Settings
	// sheep tab so neither screen grows its own copy. Each sheep is an agent
	// in the pool: creation picks name/provider/model, the list shows what it
	// runs now (task number + project), and provider/model/name can change in
	// place. The server rejects nothing by screen — a working sheep's delete
	// and provider change follow whatever the API answers.

	const PROVIDER_OPTIONS = [
		{ value: 'claude', label: 'Claude' },
		{ value: 'opencode', label: 'OpenCode' },
		{ value: 'pi', label: 'Pi' },
		{ value: 'grok', label: 'Grok' },
		{ value: 'codex', label: 'Codex' },
		{ value: 'antigravity', label: 'Antigravity' },
		{ value: 'embedded', label: 'Embedded' },
		{ value: 'magi', label: 'MAGI 🧠' },
		{ value: 'auto', label: 'Auto' }
	];

	let sheepList = $state([]);
	let loaded = $state(false);
	let modelOptions = $state({});

	let showAdd = $state(false);
	let newName = $state('');
	let newProvider = $state('claude');
	let newModel = $state('');
	let adding = $state(false);

	// Per-sheep rename drafts and LLM name suggestions, keyed by sheep name.
	let renameDraft = $state({});
	let renameBusy = $state({});
	let suggestions = $state({});
	let suggesting = $state({});
	let feedback = $state({});

	let unsubs = [];

	onMount(async () => {
		const [, modelRes] = await Promise.all([
			loadSheep(),
			apiGet('/api/config/model-options')
		]);
		if (modelRes?.data) modelOptions = modelRes.data;

		// The "what it runs now" line and the status badge follow task and
		// sheep events; a reload keeps the list authoritative without tracking
		// each event's shape here.
		for (const evt of ['status_change', 'provider_change', 'sheep_renamed', 'task_start', 'task_complete', 'task_fail', 'task_stop']) {
			unsubs.push(onSSE(evt, () => loadSheep()));
		}
	});

	onDestroy(() => unsubs.forEach(fn => fn()));

	async function loadSheep() {
		const res = await apiGet('/api/sheep');
		if (res?.data) sheepList = res.data;
		loaded = true;
	}

	async function addSheep() {
		adding = true;
		const body = { provider: newProvider };
		if (newName.trim()) body.name = newName.trim();
		if (newModel) body.model = newModel;
		const res = await apiPost('/api/sheep', body);
		if (res?.success) {
			newName = '';
			newModel = '';
			showAdd = false;
			await loadSheep();
		} else {
			feedback['__add'] = { msg: res?.message || translate('sheep.addFailed'), bad: true };
		}
		adding = false;
	}

	async function removeSheep(name) {
		if (!confirm(translate('sheep.removeConfirm', { name }))) return;
		await apiDelete(`/api/sheep/${encodeURIComponent(name)}`);
		await loadSheep();
	}

	async function changeProvider(name, provider) {
		await apiPatch(`/api/sheep/${encodeURIComponent(name)}/provider`, { provider });
		await loadSheep();
	}

	async function changeModel(name, model) {
		await apiPatch(`/api/sheep/${encodeURIComponent(name)}/model`, { model });
		await loadSheep();
	}

	function setDraft(name, value) {
		renameDraft = { ...renameDraft, [name]: value };
	}

	async function saveRename(name) {
		const value = (renameDraft[name] || '').trim();
		if (!value || value === name || renameBusy[name]) return;
		renameBusy = { ...renameBusy, [name]: true };
		const res = await apiPatch(`/api/sheep/${encodeURIComponent(name)}/name`, { name: value });
		if (res?.success) {
			feedback = { ...feedback, [name]: { msg: translate('sheep.renamed', { from: name, to: res.data?.new_name || value }), bad: false } };
			suggestions = { ...suggestions, [name]: [] };
			setDraft(name, '');
		} else {
			feedback = { ...feedback, [name]: { msg: res?.message || translate('sheep.renameFailed'), bad: true } };
		}
		renameBusy = { ...renameBusy, [name]: false };
		await loadSheep();
		setTimeout(() => { feedback = { ...feedback, [name]: null }; }, 5000);
	}

	async function loadSuggestions(name) {
		suggesting = { ...suggesting, [name]: true };
		feedback = { ...feedback, [name]: '' };
		suggestions = { ...suggestions, [name]: [] };
		const res = await apiPost('/api/sheep-names/suggest', {});
		if (res?.success && res.data?.names) {
			suggestions = { ...suggestions, [name]: res.data.names };
		} else {
			feedback = { ...feedback, [name]: { msg: res?.message || translate('sheep.suggestFailed'), bad: true } };
		}
		suggesting = { ...suggesting, [name]: false };
	}

	function modelOptsFor(provider) {
		return modelOptions[provider] || [];
	}
</script>

{#if showAdd}
	<form class="card add-form" onsubmit={(e) => { e.preventDefault(); addSheep(); }}>
		<div class="form-row">
			<div class="form-group">
				<label for="sheep-add-name">{$t('sheep.nameOptional')}</label>
				<input id="sheep-add-name" class="input" bind:value={newName} placeholder={$t('sheep.namePlaceholder')} />
			</div>
			<div class="form-group">
				<label for="sheep-add-provider">{$t('sheep.provider')}</label>
				<select id="sheep-add-provider" class="input" bind:value={newProvider} onchange={() => (newModel = '')}>
					{#each PROVIDER_OPTIONS as opt}
						<option value={opt.value}>{opt.label}</option>
					{/each}
				</select>
			</div>
			<div class="form-group">
				<label for="sheep-add-model">{$t('sheep.model')}</label>
				<select id="sheep-add-model" class="input" bind:value={newModel}>
					<option value="">{ $t('sheep.modelDefault') }</option>
					{#each modelOptsFor(newProvider) as opt}
						{#if opt.id}
							<option value={opt.id}>{opt.label}</option>
						{/if}
					{/each}
				</select>
			</div>
			<button type="submit" class="btn btn-primary" disabled={adding}>
				{adding ? $t('sheep.spawning') : $t('sheep.spawn')}
			</button>
		</div>
		{#if feedback['__add']}
			<p class="sheep-error">{$t('sheep.addFailed')}: {feedback['__add'].msg}</p>
		{/if}
	</form>
{:else}
	<div class="add-toggle">
		<button class="btn" onclick={() => showAdd = true}>
			<Icon name="plus" size={14} stroke={2.2} />
			{$t('sheep.spawn')}
		</button>
	</div>
{/if}

{#if !loaded}
	<div class="sheep-grid" aria-busy="true">
		{#each Array(12) as _}
			<div class="card sheep-card"><div class="skeleton" style="height: 28px; width: 28px"></div><div class="skeleton" style="height: 10px; width: 60%; margin-top: 12px"></div></div>
		{/each}
	</div>
{:else if sheepList.length === 0}
	<div class="card">
		<EmptyState icon="sheep" title={$t('sheep.emptyTitle')} description={$t('sheep.emptyDescription')} />
	</div>
{:else}
	<div class="sheep-grid">
		{#each sheepList as s, i (s.name)}
			<div class="card sheep-card reveal" class:working={s.status === 'working'} class:error={s.status === 'error'} style="--i: {i}">
				<div class="sheep-header">
					<span class="ava" aria-hidden="true">{[...s.name][0]}</span>
					<div class="who">
						<span class="sheep-name">{s.name}</span>
						{#if s.current_task}
							<span class="sheep-task">
								{$t('sheep.workingOn')}
								{#if s.current_task.project}
									<a class="sheep-project" href="/projects/{encodeURIComponent(s.current_task.project)}">#{s.current_task.task_id} · {s.current_task.project}</a>
								{:else}
									<a class="sheep-project" href="/tasks/{s.current_task.task_id}">#{s.current_task.task_id}</a>
								{/if}
							</span>
						{:else}
							<span class="sheep-task none">{$t('sheep.resting')}</span>
						{/if}
					</div>
					<StatusBadge status={s.status} />
				</div>

				<div class="sheep-meta">
					<select class="input provider-select" value={s.provider} aria-label={$t('sheep.providerAria', { name: s.name })}
						onchange={(e) => changeProvider(s.name, e.target.value)}>
						{#each PROVIDER_OPTIONS as opt}
							<option value={opt.value}>{opt.label}</option>
						{/each}
					</select>
					{#if modelOptsFor(s.provider).length > 0}
						<select class="input provider-select" value={s.model || ''} aria-label={$t('sheep.modelAria', { name: s.name })}
							onchange={(e) => changeModel(s.name, e.target.value)}>
							<option value="">{ $t('sheep.modelDefault') }</option>
							{#each optionsWithCurrent(modelOptsFor(s.provider), s.model) as opt}
								{#if opt.id}
									<option value={opt.id} title={opt.label}>{opt.label}</option>
								{/if}
							{/each}
						</select>
					{/if}
				</div>

				<div class="sheep-actions">
					<input
						class="input rename-input"
						type="text"
						value={renameDraft[s.name] || ''}
						placeholder={$t('sheep.renamePlaceholder')}
						maxlength="32"
						oninput={(e) => setDraft(s.name, e.target.value)}
						onkeydown={(e) => { if (e.key === 'Enter') { e.preventDefault(); saveRename(s.name); } }}
					/>
					<button class="btn btn-sm" onclick={() => saveRename(s.name)}
						disabled={!(renameDraft[s.name] || '').trim() || renameDraft[s.name].trim() === s.name || renameBusy[s.name] || s.status === 'working'}
						title={$t('sheep.renameSaveTitle')} aria-label={$t('sheep.renameSaveTitle')}>
						<Icon name="check" size={13} />
					</button>
					<button class="btn btn-sm btn-ghost" onclick={() => loadSuggestions(s.name)} disabled={suggesting[s.name] || s.status === 'working'}
						title={$t('sheep.getSuggestions')}>
						{#if suggesting[s.name]}…{:else}<Icon name="sparkles" size={13} />{/if}
					</button>
					<button class="btn btn-sm btn-ghost btn-icon del" onclick={() => removeSheep(s.name)} title={$t('sheep.remove')} aria-label={$t('sheep.removeAria', { name: s.name })}>
						<Icon name="trash" size={14} />
					</button>
				</div>

				{#if suggestions[s.name]?.length > 0}
					<div class="sheep-chips">
						{#each suggestions[s.name] as n}
							<button class="sheep-chip" onclick={() => setDraft(s.name, n)} disabled={s.status === 'working'}>{n}</button>
						{/each}
					</div>
				{/if}
				{#if feedback[s.name]}
					<p class="sheep-feedback" class:bad={feedback[s.name].bad}>{feedback[s.name].msg}</p>
				{/if}
			</div>
		{/each}
	</div>
{/if}

<style>
	.add-toggle {
		margin-bottom: 16px;
		display: flex;
		justify-content: flex-end;
	}

	.add-form {
		margin-bottom: 20px;
		padding: 18px 20px;
		border-color: var(--accent-line);
		animation: rise-in var(--dur-3) var(--ease-out) backwards;
	}

	.form-row {
		display: grid;
		grid-template-columns: 1fr 1fr 1fr auto;
		align-items: end;
		gap: 12px;
	}

	.form-group {
		display: flex;
		flex-direction: column;
		gap: 6px;
	}

	.form-group label {
		font-size: var(--fs-xs);
		font-weight: var(--fw-medium);
		color: var(--text-secondary);
	}

	.form-group .input {
		width: 100%;
		font-size: var(--fs-sm);
	}

	.sheep-grid {
		display: grid;
		grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
		gap: 12px;
	}

	.sheep-card {
		display: flex;
		flex-direction: column;
		gap: 12px;
		padding: 14px;
	}

	.sheep-header {
		display: flex;
		align-items: center;
		gap: 10px;
	}

	.ava {
		display: grid;
		place-items: center;
		width: 32px;
		height: 32px;
		flex-shrink: 0;
		margin: 2px;
		border-radius: 0;
		background: var(--p-dgray);
		box-shadow: var(--px-ring-2);
		color: var(--text-primary);
		font-weight: var(--fw-semibold);
		font-size: var(--fs-sm);
	}

	.working .ava {
		background: var(--live);
		color: #000;
	}

	.who {
		display: flex;
		flex-direction: column;
		min-width: 0;
		flex: 1;
	}

	.sheep-name {
		font-weight: var(--fw-semibold);
		font-size: var(--fs-sm);
		color: var(--text-primary);
	}

	.sheep-task {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.sheep-project {
		font-family: var(--font-mono);
		color: var(--text-tertiary);
	}

	a.sheep-project:hover {
		color: var(--accent);
		text-decoration: none;
	}

	.sheep-task.none {
		font-style: normal;
	}

	.sheep-meta {
		display: flex;
		align-items: center;
		gap: 6px;
	}

	.provider-select {
		flex: 1;
		min-width: 0;
		height: 30px;
		padding-top: 0;
		padding-bottom: 0;
		font-size: var(--fs-xs);
	}

	.sheep-actions {
		display: flex;
		align-items: center;
		gap: 6px;
	}

	.rename-input {
		flex: 1;
		min-width: 0;
		height: 30px;
		padding-top: 0;
		padding-bottom: 0;
		font-size: var(--fs-xs);
	}

	.del:hover {
		color: var(--danger-text);
		background: var(--danger-soft);
	}

	.sheep-chips {
		display: flex;
		flex-wrap: wrap;
		gap: 6px;
	}

	.sheep-chip {
		border: 1px solid var(--border-subtle);
		background: var(--bg-3);
		color: var(--text-secondary);
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		padding: 3px 8px;
		cursor: pointer;
	}

	.sheep-chip:hover {
		color: var(--highlight);
		border-color: var(--accent-line);
	}

	.sheep-feedback {
		font-size: var(--fs-2xs);
		color: var(--success);
		margin: 0;
	}

	.sheep-feedback.bad {
		color: var(--danger-text);
	}

	.sheep-error {
		font-size: var(--fs-xs);
		color: var(--danger-text);
		margin: 8px 0 0;
	}

	@media (max-width: 768px) {
		.form-row {
			grid-template-columns: 1fr;
		}
	}
</style>