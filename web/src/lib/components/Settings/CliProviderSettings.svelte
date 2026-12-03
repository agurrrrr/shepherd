<script>
	// Settings tab shared by the Codex and Antigravity CLIs. Every config key of
	// these providers ends with or starts with the provider name.
	import ProviderEnableToggle from './ProviderEnableToggle.svelte';
	import { apiPost } from '$lib/api.js';
	import { translate, t } from '$lib/i18n/index.js';

	/** @type {'codex' | 'antigravity'} */
	export let provider;
	/** Product name, e.g. "Codex". */
	export let label;
	/** Emoji the task output shows for this provider. */
	export let emoji;
	/** Command that signs the CLI in. */
	export let loginCommand;
	/** @type {Record<string, any>} */
	export let configData;
	/** @type {Array<{id: string, label: string}>} */
	export let modelOptions;
	/** @type {Record<string, boolean>} */
	export let providerEnabled;
	/** @type {{ source: string, error: string, fetched_at: string }|null} */
	export let modelInfo = null;
	/** Show that the shepherd MCP tools must be registered first. */
	export let needsMcp = false;

	$: modelKey = `model_${provider}`;
	$: pathKey = `${provider}_path`;
	$: promptKey = `custom_prompt_${provider}`;

	let refreshing = false;
	let refreshMsg = '';
	// Options read by the refresh button; null means "use the page's list".
	let liveOptions = null;

	function optionsWithCurrent(opts, current) {
		if (!current || opts.some((o) => o.id === current)) return opts;
		return [...opts, { id: current, label: current + ' (not in config)' }];
	}

	$: currentOptions = liveOptions || modelOptions || [];
	$: sourceLabel =
		liveOptions || modelInfo?.source === 'cli'
			? $t('cliSettings.sourceCli')
			: modelInfo?.source === 'fallback'
				? $t('cliSettings.sourceFallback', { error: modelInfo.error })
				: $t('cliSettings.sourcePending');

	async function refreshModels() {
		refreshing = true;
		refreshMsg = '';
		try {
			const res = await apiPost(`/api/config/cli-models/${provider}/refresh`, {});
			const data = res?.data;
			if (data?.source === 'cli' && data.models?.length) {
				liveOptions = [{ id: '', label: `${label} default` }, ...data.models];
				refreshMsg = translate('cliSettings.refreshed', { count: data.models.length });
			} else {
				refreshMsg = translate('cliSettings.refreshFailed', { error: data?.error || res?.message || '?' });
			}
		} catch (err) {
			refreshMsg = translate('cliSettings.refreshFailed', { error: err?.message || err });
		} finally {
			refreshing = false;
		}
	}
</script>

<ProviderEnableToggle {providerEnabled} {provider} label={`${emoji} ${label}`} />

<div class="setting-row">
	<label>{$t('cliSettings.loginLabel')}</label>
	<code>{loginCommand}</code>
	<span class="hint">
		{$t('cliSettings.loginHint')}
		{#if needsMcp}{$t('cliSettings.mcpHint')}{/if}
	</span>
</div>
<div class="setting-row">
	<label for={`${provider}-path`}>{label} Binary Path</label>
	<input id={`${provider}-path`} class="input" type="text" bind:value={configData[pathKey]} placeholder="auto-detect" />
	<span class="hint">{$t('cliSettings.binaryHint')}</span>
</div>
<div class="setting-row">
	<label for={`${provider}-model`}>{label} Model</label>
	<select id={`${provider}-model`} class="input" bind:value={configData[modelKey]}>
		{#each optionsWithCurrent(currentOptions, configData[modelKey]) as opt}
			<option value={opt.id}>{opt.label}</option>
		{/each}
	</select>
	<button class="btn btn-sm btn-outline" onclick={refreshModels} disabled={refreshing}>
		{refreshing ? $t('cliSettings.reading') : $t('cliSettings.refreshButton')}
	</button>
	<span class="hint">
		{$t('cliSettings.modelHint', { source: sourceLabel })}
		{#if refreshMsg}<span class="refresh-msg">{refreshMsg}</span>{/if}
	</span>
</div>
<div class="setting-row">
	<label for={`${provider}-limit`}>Per-Group Limit</label>
	<div class="conc-limits">
		<div class="conc-row">
			<span class="conc-label">{emoji} {label}</span>
			<input id={`${provider}-limit`} class="input conc-input" type="number" bind:value={configData.concurrency_limits[provider]} min="0" max="50" placeholder="0" />
		</div>
	</div>
	<span class="hint">{$t('cliSettings.concurrencyHint')}</span>
</div>
<div class="setting-row column">
	<label for={`${provider}-prompt`}>Custom Prompt — {label}</label>
	<textarea
		id={`${provider}-prompt`}
		class="input textarea"
		bind:value={configData[promptKey]}
		rows="6"
		placeholder={$t('cliSettings.promptPlaceholder')}
	></textarea>
	<span class="hint">{$t('cliSettings.promptHint', { name: label })}</span>
</div>

<style>
	.setting-row {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		column-gap: 16px;
		row-gap: 6px;
	}

	.setting-row > label:not(.toggle) {
		font-size: var(--fs-sm);
		font-weight: 500;
		flex: 0 0 180px;
		color: var(--text-primary);
	}

	.setting-row .input {
		flex: 1 1 200px;
		max-width: 340px;
		min-width: 0;
	}

	.setting-row:not(.column) > .hint {
		flex: 0 0 calc(100% - 196px);
		margin-left: 196px;
		min-width: 0;
	}

	.conc-limits {
		flex: 1 1 200px;
		display: flex;
		flex-direction: column;
		gap: 8px;
		max-width: 320px;
		min-width: 0;
	}

	.conc-row {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 12px;
	}

	.conc-label {
		font-size: var(--fs-sm);
		color: var(--text-secondary);
	}

	.setting-row .conc-input {
		flex: 0 0 90px;
		max-width: 90px;
	}

	.setting-row.column {
		flex-direction: column;
		align-items: stretch;
		gap: 8px;
	}

	.setting-row.column > label:not(.toggle) {
		flex: none;
	}

	/* Column rows stack vertically, so the row's 200px flex-basis would become
	   the field's height; let the field size itself instead. */
	.setting-row.column .input {
		flex: none;
		max-width: none;
	}

	.textarea {
		width: 100%;
		resize: vertical;
		font-family: inherit;
		line-height: 1.5;
		padding: 8px 10px;
	}

	.hint {
		font-size: var(--fs-xs);
		color: var(--text-tertiary);
		line-height: 1.55;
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
			gap: 6px;
		}
		.setting-row > label:not(.toggle) {
			flex: none;
		}
		.setting-row .input {
			flex: none;
			max-width: none;
		}
		.setting-row:not(.column) > .hint {
			flex: 0 0 100%;
			margin-left: 0;
		}
	}
</style>
