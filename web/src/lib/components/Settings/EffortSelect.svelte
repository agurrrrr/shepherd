<script>
	// Effort setting of one provider (config key `effort_<provider>`). It goes
	// right below the model select of the provider's tab, with the same options:
	//
	//   <EffortSelect provider="claude" label="Claude" {configData} options={modelOptions} />
	//
	// The levels are the `effort_levels` that GET /api/config/model-options gives
	// for the chosen model (`model_<provider>`). An empty list is a model that
	// takes no effort; without the key the list does not say.
	import { t } from '$lib/i18n/index.js';

	/** @type {string} */
	export let provider;
	/** Product name, e.g. "Claude". */
	export let label;
	/** @type {Record<string, any>} */
	export let configData;
	/** @type {Array<{id: string, resolved_model?: string, effort_levels?: string[]}>} */
	export let options;

	$: key = `effort_${provider}`;
	$: effort = configData[key];
	$: model = configData[`model_${provider}`] || '';
	$: levels = options.find((o) => o.id === model || (model && o.resolved_model === model))?.effort_levels;
	$: unsupported = !!effort && !!levels && !levels.includes(effort);
	// The saved level stays an option even when the model does not take it, so
	// that picking another model never changes the setting unnoticed.
	$: choices = [...new Set([...(levels || []), effort].filter(Boolean))];
	$: hint = !levels ? 'effortSettings.unknownHint' : levels.length ? 'effortSettings.hint' : 'effortSettings.noneHint';
</script>

<div class="setting-row">
	<label for={`${provider}-effort`}>{label} Effort</label>
	<select id={`${provider}-effort`} class="input" bind:value={configData[key]}>
		<option value="">CLI default</option>
		{#each choices as level (level)}
			<option value={level}>{unsupported && level === effort ? $t('effortSettings.unsupported', { level }) : level}</option>
		{/each}
	</select>
	<span class="hint">{$t(hint)}</span>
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
