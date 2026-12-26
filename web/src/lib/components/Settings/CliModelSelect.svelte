<script>
	// Model select of a provider whose list the daemon reads from the CLI (Claude,
	// Codex, Antigravity), with the button that reads the list again:
	//
	//   <CliModelSelect provider="claude" label="Claude" {configData}
	//     bind:options={modelOptions} bind:info={modelInfo} />
	//
	// options and info are bound up to the settings page, so that a re-read also
	// reaches the other model selects there.
	import { apiPost } from '$lib/api.js';
	import { optionsWithCurrent } from '$lib/modelOptions.js';
	import { formatDateTime } from '$lib/shepherdFormat.js';
	import { translate, t } from '$lib/i18n/index.js';

	/** @type {'claude' | 'codex' | 'antigravity'} */
	export let provider;
	/** Product name, e.g. "Codex". */
	export let label;
	/** @type {Record<string, any>} */
	export let configData;
	/** @type {Array<{id: string, label: string}>} */
	export let options;
	/** @type {{ source: string, error: string, fetched_at: string }|undefined} */
	export let info;

	$: modelKey = `model_${provider}`;
	$: readAt = formatDateTime(info?.fetched_at);
	$: source =
		info?.source === 'cli'
			? $t('cliSettings.sourceCli', { time: readAt })
			: info?.source === 'fallback'
				? $t('cliSettings.sourceFallback', { time: readAt, error: info.error })
				: $t('cliSettings.sourcePending');

	let refreshing = false;
	let refreshMsg = '';

	async function refreshModels() {
		refreshing = true;
		refreshMsg = '';
		try {
			const res = await apiPost(`/api/config/cli-models/${provider}/refresh`, {});
			if (!res?.success) throw new Error(res?.message || '?');
			const { models, ...readInfo } = res.data;
			options = models;
			info = readInfo;
			// A failed read shows in the source text, with its reason.
			if (info.source === 'cli') {
				refreshMsg = translate('cliSettings.refreshed', { count: options.filter((o) => o.id).length });
			}
		} catch (err) {
			refreshMsg = translate('cliSettings.refreshFailed', { error: err?.message || err });
		} finally {
			refreshing = false;
		}
	}
</script>

<div class="setting-row">
	<label for={`${provider}-model`}>{label} Model</label>
	<select id={`${provider}-model`} class="input" bind:value={configData[modelKey]}>
		{#each optionsWithCurrent(options, configData[modelKey]) as opt}
			<option value={opt.id}>{opt.label}</option>
		{/each}
	</select>
	<button class="btn btn-sm btn-outline" onclick={refreshModels} disabled={refreshing}>
		{refreshing ? $t('cliSettings.reading') : $t('cliSettings.refreshButton')}
	</button>
	<span class="hint">
		{$t('cliSettings.modelHint', { source })}
		{#if refreshMsg}<span class="refresh-msg">{refreshMsg}</span>{/if}
	</span>
</div>

<style>
	.setting-row {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		column-gap: 16px;
		row-gap: 6px;
	}

	label {
		font-size: var(--fs-sm);
		font-weight: 500;
		flex: 0 0 180px;
		color: var(--text-primary);
	}

	.input {
		flex: 1 1 200px;
		max-width: 340px;
		min-width: 0;
	}

	.hint {
		flex: 0 0 calc(100% - 196px);
		margin-left: 196px;
		min-width: 0;
		font-size: var(--fs-xs);
		color: var(--text-tertiary);
		line-height: 1.55;
		overflow-wrap: anywhere;
	}

	.btn-outline {
		background: transparent;
		color: var(--text-primary);
		border: 1px solid var(--border);
	}

	.btn-outline:hover:not(:disabled) {
		border-color: var(--accent);
		color: var(--accent);
	}

	.refresh-msg {
		display: block;
		margin-top: 4px;
		color: var(--text-secondary);
	}

	@media (max-width: 768px) {
		.setting-row {
			flex-direction: column;
			align-items: stretch;
		}
		label,
		.input {
			flex: none;
			max-width: none;
		}
		.hint {
			flex: 0 0 100%;
			margin-left: 0;
		}
	}
</style>
