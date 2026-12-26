<script>
	import { onMount } from 'svelte';
	import { apiGet, apiPut } from '$lib/api.js';
	import { optionsWithCurrent } from '$lib/modelOptions.js';
	import { translate, t } from '$lib/i18n/index.js';

	import ProviderEnableToggle from './ProviderEnableToggle.svelte';

	/** @type {{ embedded_active_id: string, custom_prompt_embedded: string }} */
	export let configData;
	/** @type {{ claude: boolean, opencode: boolean, pi: boolean, grok: boolean, codex: boolean, antigravity: boolean, embedded: boolean, magi: boolean }} */
	export let providerEnabled;
	/** @type {{ claude: Array, opencode: Array, pi: Array, grok: Array, codex: Array, antigravity: Array, embedded: Array }} */
	export let modelOptions;

	let embeddedEndpoints = [];
	let loaded = false;

	let magiConfig = defaultMagiConfig();
	let magiErrors = [];
	let magiWarnings = [];
	let magiSaving = false;
	let magiSaveMsg = '';

	const PERSONAS = [
		{ value: 'melchior', key: 'magiSettings.persona.melchior' },
		{ value: 'balthasar', key: 'magiSettings.persona.balthasar' },
		{ value: 'casper', key: 'magiSettings.persona.casper' },
		{ value: 'custom', label: 'custom' }
	];

	const PROVIDERS = [
		{ value: 'embedded', label: '🟣 Embedded' },
		{ value: 'claude_cli', label: '🟠 Claude CLI' },
		{ value: 'opencode_cli', label: '🟢 OpenCode CLI' },
		{ value: 'grok_cli', label: '⚫ Grok CLI' },
		{ value: 'codex_cli', label: '🟤 Codex CLI' },
		{ value: 'antigravity_cli', label: '🟡 Antigravity CLI' }
	];

	function defaultMagiConfig() {
		return {
			enabled: false,
			proposers: [
				{ provider: 'embedded', endpoint_id: '', persona: 'melchior', display_name: '', custom_prompt: '', model_id: '', timeout_seconds: 0 },
				{ provider: 'embedded', endpoint_id: '', persona: 'balthasar', display_name: '', custom_prompt: '', model_id: '', timeout_seconds: 0 },
				{ provider: 'embedded', endpoint_id: '', persona: 'casper', display_name: '', custom_prompt: '', model_id: '', timeout_seconds: 0 }
			],
			aggregator: { type: 'claude_cli', endpoint_id: '', model_id: '' },
			escalation: { confidence_threshold: 7, max_debate_rounds: 1 },
			proposer_timeout_seconds: 120,
			mode: 'advisory'
		};
	}

	async function loadEndpoints() {
		const res = await apiGet('/api/config/embedded');
		if (res?.data) {
			embeddedEndpoints = res.data.endpoints || [];
			loaded = true;
		}
	}

	async function loadMagiConfig() {
		const res = await apiGet('/api/config/magi');
		if (res?.data) {
			magiConfig = res.data.magi || defaultMagiConfig();
			// Backfill provider defaults for backward compat
			for (const p of magiConfig.proposers) {
				if (!p.provider) p.provider = 'embedded';
				if (!p.model_id) p.model_id = '';
				if (!p.timeout_seconds) p.timeout_seconds = 0;
			}
			if (!magiConfig.aggregator.model_id) magiConfig.aggregator.model_id = '';
			magiErrors = res.data.errors || [];
			magiWarnings = res.data.warnings || [];
		} else {
			magiConfig = defaultMagiConfig();
		}
	}

	async function saveMagiConfig() {
		if (!magiConfig) return;
		magiSaving = true;
		magiSaveMsg = '';
		try {
			for (const p of magiConfig.proposers) {
				p.timeout_seconds = Number(p.timeout_seconds) || 0;
			}
			const res = await apiPut('/api/config/magi', magiConfig);
			if (res?.success) {
				magiSaveMsg = translate('magiSettings.saved');
				await loadMagiConfig();
			} else if (res?.errors) {
				magiErrors = res.errors;
				magiSaveMsg = translate('magiSettings.saveFailed');
			} else {
				magiSaveMsg = '❌ ' + (res?.message || translate('magiSettings.saveError'));
			}
		} catch (e) {
			magiSaveMsg = '❌ ' + e.message;
		}
		magiSaving = false;
		setTimeout(() => { magiSaveMsg = ''; }, 5000);
	}

	onMount(() => {
		loadEndpoints();
		loadMagiConfig();
	});
</script>

<ProviderEnableToggle {providerEnabled} provider="magi" label="🧠 MAGI" />

<p class="hint">{$t('magiSettings.intro')}</p>

<div class="magi-section">
	<div class="magi-header">
		<h3>{$t('magiSettings.title')}</h3>
		<label class="toggle">
			<input type="checkbox" bind:checked={magiConfig.enabled} />
			<span>{magiConfig?.enabled ? $t('magiSettings.enabled') : $t('magiSettings.disabled')}</span>
		</label>
	</div>

	{#if magiErrors.length > 0}
		<div class="magi-banner magi-banner-error">
			<strong>{$t('magiSettings.errorsLabel')}</strong>
			<ul>{#each magiErrors as e}<li>{e}</li>{/each}</ul>
		</div>
	{/if}
	{#if magiWarnings.length > 0}
		<div class="magi-banner magi-banner-warning">
			<strong>{$t('magiSettings.warningsLabel')}</strong>
			<ul>{#each magiWarnings as w}<li>{w}</li>{/each}</ul>
		</div>
	{/if}

	{#if magiConfig}
		<!-- Proposers -->
		<div class="magi-subsection">
			<h4>{$t('magiSettings.proposersTitle')}</h4>
			{#each magiConfig.proposers as proposer, i}
				<div class="magi-proposer">
					<span class="magi-proposer-label">{$t('magiSettings.proposerN', { n: i + 1 })}</span>

					<!-- Provider selector -->
					<select class="input magi-input magi-provider-select" bind:value={proposer.provider}>
						{#each PROVIDERS as p}
							<option value={p.value}>{p.label}</option>
						{/each}
					</select>

					<!-- Endpoint/Model selector based on provider -->
					{#if proposer.provider === 'embedded'}
						<select class="input magi-input" bind:value={proposer.endpoint_id}>
							<option value="">{$t('magiSettings.endpointOption')}</option>
							{#each embeddedEndpoints as ep}
								{#if ep.enabled}
									<option value={ep.id}>{ep.label || ep.id} ({ep.model})</option>
								{/if}
							{/each}
						</select>
					{:else if proposer.provider === 'claude_cli'}
						<select class="input magi-input" bind:value={proposer.model_id}>
							{#each optionsWithCurrent(modelOptions?.claude || [], proposer.model_id) as m}
								<option value={m.id}>{m.label}</option>
							{/each}
						</select>
					{:else if proposer.provider === 'opencode_cli'}
						<select class="input magi-input" bind:value={proposer.model_id}>
							{#each modelOptions?.opencode || [] as m}
								<option value={m.id}>{m.label}</option>
							{/each}
						</select>
					{:else if proposer.provider === 'grok_cli'}
						<select class="input magi-input" bind:value={proposer.model_id}>
							<option value="">{$t('magiSettings.defaultModelOption')}</option>
							{#each modelOptions?.grok || [] as m}
								<option value={m.id}>{m.label}</option>
							{/each}
						</select>
					{:else if proposer.provider === 'codex_cli'}
						<select class="input magi-input" bind:value={proposer.model_id}>
							<option value="">{$t('magiSettings.defaultModelOption')}</option>
							{#each modelOptions?.codex || [] as m}
								<option value={m.id}>{m.label}</option>
							{/each}
						</select>
					{:else if proposer.provider === 'antigravity_cli'}
						<select class="input magi-input" bind:value={proposer.model_id}>
							<option value="">{$t('magiSettings.defaultModelOption')}</option>
							{#each modelOptions?.antigravity || [] as m}
								<option value={m.id}>{m.label}</option>
							{/each}
						</select>
					{/if}

					<!-- Persona -->
					<select class="input magi-input" bind:value={proposer.persona}>
						{#each PERSONAS as p}
							<option value={p.value}>{p.key ? $t(p.key) : p.label}</option>
						{/each}
					</select>

					<!-- Display name -->
					<input
						class="input magi-input magi-display-name"
						type="text"
						bind:value={proposer.display_name}
						placeholder={$t('magiSettings.displayNamePlaceholder')}
					/>

					<!-- Per-slot timeout override -->
					<input
						class="input magi-input magi-timeout-input"
						type="number" min="0" max="3600" step="30"
						placeholder={$t('magiSettings.globalTimeoutPlaceholder')}
						bind:value={proposer.timeout_seconds}
						title={$t('magiSettings.slotTimeoutTitle')}
					/>

					{#if proposer.persona === 'custom'}
						<textarea
							class="input textarea magi-custom-prompt"
							bind:value={proposer.custom_prompt}
							rows="2"
							placeholder={$t('magiSettings.customPersonaPlaceholder')}
						></textarea>
					{/if}
				</div>
			{/each}
		</div>

		<!-- Aggregator -->
		<div class="magi-subsection">
			<h4>{$t('magiSettings.aggregatorTitle')}</h4>
			<div class="magi-aggregator">
				<label class="toggle">
					<input type="radio" name="aggregator-type" value="claude_cli" bind:group={magiConfig.aggregator.type} />
					<span>Claude CLI</span>
				</label>
				<label class="toggle">
					<input type="radio" name="aggregator-type" value="opencode_cli" bind:group={magiConfig.aggregator.type} />
					<span>OpenCode CLI</span>
				</label>
				<label class="toggle">
					<input type="radio" name="aggregator-type" value="grok_cli" bind:group={magiConfig.aggregator.type} />
					<span>Grok CLI</span>
				</label>
				<label class="toggle">
					<input type="radio" name="aggregator-type" value="codex_cli" bind:group={magiConfig.aggregator.type} />
					<span>Codex CLI</span>
				</label>
				<label class="toggle">
					<input type="radio" name="aggregator-type" value="antigravity_cli" bind:group={magiConfig.aggregator.type} />
					<span>Antigravity CLI</span>
				</label>
				<label class="toggle">
					<input type="radio" name="aggregator-type" value="endpoint" bind:group={magiConfig.aggregator.type} />
					<span>Endpoint</span>
				</label>
				{#if magiConfig.aggregator.type === 'endpoint'}
					<select class="input magi-input" bind:value={magiConfig.aggregator.endpoint_id}>
						<option value="">{$t('magiSettings.endpointOption')}</option>
						{#each embeddedEndpoints as ep}
							{#if ep.enabled}
								<option value={ep.id}>{ep.label || ep.id} ({ep.model})</option>
							{/if}
						{/each}
					</select>
				{:else if magiConfig.aggregator.type === 'claude_cli'}
					<select class="input magi-input" bind:value={magiConfig.aggregator.model_id}>
						<option value="">{$t('magiSettings.defaultModelOption')}</option>
						{#each optionsWithCurrent(modelOptions?.claude || [], magiConfig.aggregator.model_id) as m}
							<option value={m.id}>{m.label}</option>
						{/each}
					</select>
				{:else if magiConfig.aggregator.type === 'opencode_cli'}
					<select class="input magi-input" bind:value={magiConfig.aggregator.model_id}>
						<option value="">{$t('magiSettings.defaultModelOption')}</option>
						{#each modelOptions?.opencode || [] as m}
							<option value={m.id}>{m.label}</option>
						{/each}
					</select>
				{:else if magiConfig.aggregator.type === 'grok_cli'}
					<select class="input magi-input" bind:value={magiConfig.aggregator.model_id}>
						<option value="">{$t('magiSettings.defaultModelOption')}</option>
						{#each modelOptions?.grok || [] as m}
							<option value={m.id}>{m.label}</option>
						{/each}
					</select>
				{:else if magiConfig.aggregator.type === 'codex_cli'}
					<select class="input magi-input" bind:value={magiConfig.aggregator.model_id}>
						<option value="">{$t('magiSettings.defaultModelOption')}</option>
						{#each modelOptions?.codex || [] as m}
							<option value={m.id}>{m.label}</option>
						{/each}
					</select>
				{:else if magiConfig.aggregator.type === 'antigravity_cli'}
					<select class="input magi-input" bind:value={magiConfig.aggregator.model_id}>
						<option value="">{$t('magiSettings.defaultModelOption')}</option>
						{#each modelOptions?.antigravity || [] as m}
							<option value={m.id}>{m.label}</option>
						{/each}
					</select>
				{/if}
			</div>
			<p class="hint">{$t('magiSettings.aggregatorHint')}</p>
		</div>

		<!-- Escalation -->
		<div class="magi-subsection">
			<h4>{$t('magiSettings.escalationTitle')}</h4>
			<div class="setting-row">
				<label>{$t('magiSettings.confidenceLabel')}</label>
				<input type="range" min="0" max="10" bind:value={magiConfig.escalation.confidence_threshold} />
				<span class="magi-range-value">{magiConfig.escalation.confidence_threshold}/10</span>
			</div>
			<div class="setting-row">
				<label>{$t('magiSettings.debateRoundsLabel')}</label>
				<select class="input magi-input" bind:value={magiConfig.escalation.max_debate_rounds}>
					<option value={0}>{$t('magiSettings.roundsNone')}</option>
					<option value={1}>{$t('magiSettings.roundsDefault')}</option>
				</select>
			</div>
			<div class="setting-row">
				<label>{$t('magiSettings.timeoutLabel')}</label>
				<input class="input magi-input" type="number" min="30" max="600" bind:value={magiConfig.proposer_timeout_seconds} />
				<span class="hint" style="flex: 0 0 auto;">{$t('magiSettings.timeoutHint')}</span>
			</div>
		</div>

		<div class="magi-actions">
			<button class="btn btn-primary" onclick={saveMagiConfig} disabled={magiSaving}>
				{magiSaving ? $t('common.saving') : $t('magiSettings.saveButton')}
			</button>
			{#if magiSaveMsg}<span class="magi-save-msg">{magiSaveMsg}</span>{/if}
		</div>
	{/if}
</div>

<style>
	h3 { font-size: var(--fs-base); font-weight: 600; margin: 0 0 4px; }
	p.hint { font-size: var(--fs-xs); color: var(--text-secondary); margin: 4px 0 12px; }

	.toggle {
		display: flex;
		align-items: center;
		gap: 8px;
		cursor: pointer;
		font-weight: 400;
		min-width: 0;
	}

	input[type="range"] { accent-color: var(--accent); }

	input.input, select.input, textarea.input {
		font-family: inherit;
		font-size: var(--fs-sm);
		padding: 6px 10px;
		background: var(--bg-input);
		border: 1px solid var(--border);
		border-radius: 0;
	color: var(--text-primary);
	outline: none;
	width: 100%;
	box-sizing: border-box;
}

select.input { cursor: pointer; }

.textarea {
	width: 100%;
	resize: vertical;
	font-family: inherit;
	line-height: 1.5;
	padding: 8px 10px;
}


.magi-section {
	margin-top: 8px;
}
.magi-header {
	display: flex;
	align-items: center;
	gap: 12px;
	margin-bottom: 8px;
}
.magi-header h3 {
	margin: 0;
	font-size: var(--fs-base);
	font-weight: 600;
}
.magi-subsection {
	margin-top: 16px;
}
.magi-subsection h4 {
	font-size: var(--fs-sm);
	font-weight: 600;
	margin: 0 0 8px;
}
.magi-proposer {
	display: flex;
	flex-wrap: wrap;
	align-items: center;
	gap: 8px;
	margin-bottom: 8px;
	padding-bottom: 8px;
	border-bottom: 1px solid var(--border);
}
.magi-proposer:last-child {
	border-bottom: none;
}
.magi-proposer-label {
	font-size: var(--fs-xs);
	font-weight: 600;
	min-width: 60px;
}
.magi-input {
	flex: 1 1 160px;
	max-width: 260px;
	min-width: 0;
}
.magi-provider-select {
	flex: 0 1 140px;
	max-width: 160px;
}
.magi-custom-prompt {
	flex: 1 1 100%;
	max-width: none;
	resize: vertical;
}
.magi-display-name {
	flex: 0 1 140px;
	max-width: 160px;
}
.magi-timeout-input { max-width: 90px; }
.magi-aggregator {
	display: flex;
	align-items: center;
	gap: 16px;
	flex-wrap: wrap;
	margin-bottom: 4px;
}
.magi-range-value {
	font-size: var(--fs-xs);
	font-weight: 600;
	min-width: 40px;
}
.magi-banner {
	border-radius: 0;
	padding: 8px 12px;
	margin: 8px 0;
	font-size: var(--fs-xs);
}
.magi-banner ul {
	margin: 4px 0 0;
	padding-left: 16px;
}
.magi-banner-error {
	background: var(--danger-soft);
	border: 2px solid var(--danger);
}
.magi-banner-warning {
	background: var(--warning-soft);
	border: 2px solid var(--warning);
}
.magi-actions {
	display: flex;
	align-items: center;
	gap: 12px;
	margin-top: 16px;
}
.magi-save-msg {
	font-size: var(--fs-xs);
}

.setting-row {
	display: flex;
	flex-wrap: wrap;
	align-items: center;
	column-gap: 16px;
	row-gap: 6px;
	margin-bottom: 8px;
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
.magi-proposer { flex-direction: column; align-items: stretch; }
.magi-input, .magi-provider-select { max-width: none; }
}
</style>
