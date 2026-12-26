<script>
	// Settings tab shared by the Codex and Antigravity CLIs. Every config key of
	// these providers ends with or starts with the provider name.
	import ProviderEnableToggle from './ProviderEnableToggle.svelte';
	import CliSetup from './CliSetup.svelte';
	import CliModelSelect from './CliModelSelect.svelte';
	import EffortSelect from './EffortSelect.svelte';
	import { t } from '$lib/i18n/index.js';

	/** @type {'codex' | 'antigravity'} */
	export let provider;
	/** Product name, e.g. "Codex". */
	export let label;
	/** Emoji the task output shows for this provider. */
	export let emoji;
	/** @type {Record<string, any>} */
	export let configData;
	/** @type {Array<{id: string, label: string}>} */
	export let modelOptions;
	/** @type {Record<string, boolean>} */
	export let providerEnabled;
	/** @type {{ source: string, error: string, fetched_at: string }|undefined} */
	export let modelInfo;
	/** Show that the shepherd MCP tools must be registered first. */
	export let needsMcp = false;

	$: pathKey = `${provider}_path`;
	$: promptKey = `custom_prompt_${provider}`;
</script>

<ProviderEnableToggle {providerEnabled} {provider} label={`${emoji} ${label}`} />

<CliSetup {provider} {label} />
{#if needsMcp}<p class="hint">{$t('cliSettings.mcpHint')}</p>{/if}
<div class="setting-row">
	<label for={`${provider}-path`}>{label} Binary Path</label>
	<input id={`${provider}-path`} class="input" type="text" bind:value={configData[pathKey]} placeholder="auto-detect" />
	<span class="hint">{$t('cliSettings.binaryHint')}</span>
</div>
<CliModelSelect {provider} {label} {configData} bind:options={modelOptions} bind:info={modelInfo} />
{#if provider === 'codex'}
	<EffortSelect provider="codex" label="Codex" {configData} options={modelOptions} />
{/if}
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
