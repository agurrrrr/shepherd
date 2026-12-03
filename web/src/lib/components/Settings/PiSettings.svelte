<script>
	import ProviderEnableToggle from './ProviderEnableToggle.svelte';
	import CliSetup from './CliSetup.svelte';
	import { t } from '$lib/i18n/index.js';

	/** @type {{ model_pi: string, custom_prompt_pi: string, concurrency_limits: Record<string, number> }} */
	export let configData;
	/** @type {Array<{id: string, label: string}>} */
	export let modelOptions;
	/** @type {{ claude: boolean, opencode: boolean, pi: boolean, embedded: boolean }} */
	export let providerEnabled;

	function optionsWithCurrent(opts, current) {
		if (!current) return opts;
		if (opts.some((o) => o.id === current)) return opts;
		return [...opts, { id: current, label: current + ' (not in config)' }];
	}
</script>

<ProviderEnableToggle {providerEnabled} provider="pi" label="🔵 Pi" />
<CliSetup provider="pi" label="Pi" />

<div class="setting-row">
	<label>Pi Model</label>
	<select class="input" bind:value={configData.model_pi}>
		{#each optionsWithCurrent(modelOptions, configData.model_pi) as opt}
			<option value={opt.id}>{opt.label}</option>
		{/each}
	</select>
</div>
<div class="setting-row">
	<label>Per-Group Limits</label>
	<div class="conc-limits">
		{#each modelOptions as opt}
			{@const key = opt.id ? `pi/${opt.id}` : 'pi'}
			<div class="conc-row">
				<span class="conc-label" title={opt.id ? opt.id : $t('piSettings.defaultGroupTitle')}>🔵 {opt.id ? opt.label : $t('piSettings.defaultGroupLabel')}</span>
				<input class="input conc-input" type="number" bind:value={configData.concurrency_limits[key]} min="0" max="50" placeholder="0" />
			</div>
		{/each}
	</div>
	<span class="hint">{$t('piSettings.concurrencyHint')}</span>
</div>
<div class="setting-row column">
	<label>Custom Prompt — Pi</label>
	<textarea
		class="input textarea"
		bind:value={configData.custom_prompt_pi}
		rows="6"
		placeholder={$t('piSettings.promptPlaceholder')}
	></textarea>
	<span class="hint">Injected only when the task runs on Pi.</span>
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
