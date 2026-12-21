<script>
	import PushSettings from './PushSettings.svelte';
	import SheepNamingSection from './SheepNamingSection.svelte';
	import { t } from '$lib/i18n/index.js';
	import { uploadLimitBytes } from '$lib/stores.js';
	import { MAX_UPLOAD_MB_CEIL, formatBytes } from '$lib/uploadLimit.js';
	import { BASH_TIMEOUT_CEIL_SECONDS, BASH_TIMEOUT_DEFAULT_SECONDS } from '$lib/bashTimeout.js';

	/** @type {{ language: string, default_provider: string, max_sheep: number, max_concurrent_tasks: number, concurrency_limits: Record<string, number>, task_timeout: string, bash_timeout: number, auto_approve: boolean, enable_file_browser: boolean, max_upload_mb: number, session_reuse: boolean, include_task_history: boolean, include_mcp_guide: boolean, include_sheep_memory: boolean, sheep_memory_prompt: string, wiki_enabled: boolean, wiki_auto_ingest: boolean, task_checkpoint_enabled: boolean, task_checkpoint_retention_days: number, worktree_retention_days: number, wiki_max_context_pages: number, wiki_max_page_content_chars: number, discord_notifications_enabled: boolean, discord_webhook_url: string, discord_notify_on_complete: boolean, discord_notify_on_fail: boolean, webpush_enabled: boolean, webpush_notify_on_complete: boolean, webpush_notify_on_fail: boolean, server_host: string, server_port: number, model_claude: string }} */
	export let configData;
</script>

<!-- Language -->
<div class="setting-row">
	<label>Language</label>
	<select class="input" bind:value={configData.language}>
		<option value="ko">한국어</option>
		<option value="en">English</option>
	</select>
</div>

<!-- Default Provider -->
<div class="setting-row">
	<label>Default Provider</label>
	<select class="input" bind:value={configData.default_provider}>
		<option value="claude">Claude</option>
		<option value="opencode">OpenCode</option>
		<option value="pi">Pi</option>
		<option value="grok">Grok</option>
		<option value="codex">Codex</option>
		<option value="antigravity">Antigravity</option>
		<option value="embedded">{$t('commonSettings.providerEmbeddedOption')}</option>
		<option value="auto">Auto</option>
	</select>
	<span class="hint">{$t('commonSettings.providerTabHint')}</span>
</div>

<!-- Max Sheep -->
<div class="setting-row">
	<label>Max Sheep</label>
	<input class="input" type="number" bind:value={configData.max_sheep} min="1" max="50" />
</div>

<!-- Max Concurrent Tasks -->
<div class="setting-row">
	<label>Max Concurrent Tasks</label>
	<input class="input" type="number" bind:value={configData.max_concurrent_tasks} min="0" max="50" />
	<span class="hint">{$t('commonSettings.maxConcurrentHint')}</span>
</div>

<!-- Task Timeout -->
<div class="setting-row">
	<label>Task Timeout</label>
	<input class="input" type="text" bind:value={configData.task_timeout} placeholder="4h" />
	<span class="hint">Per-task execution cap (e.g. <code>30m</code>, <code>4h</code>). <code>unlimited</code> or <code>0</code> to disable. Default: 4h.</span>
</div>

<!-- Auto Approve -->
<div class="setting-row">
	<label>Auto Approve</label>
	<label class="toggle">
		<input type="checkbox" bind:checked={configData.auto_approve} />
		<span>{configData.auto_approve ? 'Enabled' : 'Disabled'}</span>
	</label>
</div>

<!-- File Browser -->
<div class="setting-row">
	<label>File Browser</label>
	<label class="toggle">
		<input type="checkbox" bind:checked={configData.enable_file_browser} />
		<span>{configData.enable_file_browser ? 'Enabled' : 'Disabled'}</span>
	</label>
</div>

<!-- Max Upload Size -->
<div class="setting-row">
	<label>{$t('commonSettings.maxUploadLabel')}</label>
	<div class="upload-size">
		<input
			class="input"
			type="number"
			bind:value={configData.max_upload_mb}
			min="1"
			max={MAX_UPLOAD_MB_CEIL}
			step="1"
		/>
		<span class="hint">MB</span>
	</div>
	<span class="hint">{$t('commonSettings.maxUploadHint', { max: MAX_UPLOAD_MB_CEIL, current: formatBytes($uploadLimitBytes) })}</span>
</div>

<!-- Bash Tool Timeout -->
<div class="setting-row">
	<label>{$t('commonSettings.bashTimeoutLabel')}</label>
	<div class="upload-size">
		<input
			class="input"
			type="text"
			bind:value={configData.bash_timeout}
			placeholder={BASH_TIMEOUT_DEFAULT_SECONDS}
		/>
		<span class="hint">s</span>
	</div>
	<span class="hint">{$t('commonSettings.bashTimeoutHint', { max: BASH_TIMEOUT_CEIL_SECONDS, def: BASH_TIMEOUT_DEFAULT_SECONDS })}</span>
</div>

<!-- Prompt Injection -->
<div class="setting-section">Prompt Injection</div>

<div class="setting-row">
	<label>Session Reuse</label>
	<label class="toggle">
		<input type="checkbox" bind:checked={configData.session_reuse} />
		<span>{configData.session_reuse ? 'Reuse' : 'Fresh'}</span>
	</label>
</div>

<div class="setting-row">
	<label>Task History</label>
	<label class="toggle">
		<input type="checkbox" bind:checked={configData.include_task_history} />
		<span>{configData.include_task_history ? 'Enabled' : 'Disabled'}</span>
	</label>
</div>

<div class="setting-row">
	<label>MCP Guide</label>
	<label class="toggle">
		<input type="checkbox" bind:checked={configData.include_mcp_guide} />
		<span>{configData.include_mcp_guide ? 'Enabled' : 'Disabled'}</span>
	</label>
</div>

<div class="setting-row">
	<label>Sheep Memory</label>
	<label class="toggle">
		<input type="checkbox" bind:checked={configData.include_sheep_memory} />
		<span>{configData.include_sheep_memory ? 'Enabled' : 'Disabled'}</span>
	</label>
	<span class="hint">{$t('commonSettings.sheepMemoryHint')}</span>
</div>

<div class="setting-row column">
	<label>Sheep Memory — System Prompt</label>
	<textarea
		class="input textarea"
		bind:value={configData.sheep_memory_prompt}
		rows="10"
		placeholder={$t('commonSettings.sheepMemoryPromptPlaceholder')}
	></textarea>
	<span class="hint">{$t('commonSettings.memoryDirTokenHint')}</span>
</div>

<!-- LLM sheep naming (#638) — its own GET/PUT endpoints, not the shared config form -->
<SheepNamingSection />

<!-- Wiki -->
<hr class="setting-divider" />
<div class="setting-section-title">Wiki</div>
<div class="setting-row">
	<label>Wiki Enabled</label>
	<div class="toggle">
		<input type="checkbox" bind:checked={configData.wiki_enabled} />
		<span>{configData.wiki_enabled ? 'Enabled' : 'Disabled'}</span>
	</div>
</div>
<div class="setting-row">
	<label>Auto Ingest</label>
	<div class="toggle">
		<input type="checkbox" bind:checked={configData.wiki_auto_ingest} />
		<span>{configData.wiki_auto_ingest ? 'Enabled' : 'Disabled'}</span>
	</div>
</div>
<div class="setting-row">
	<label>Task Checkpoints</label>
	<div class="toggle">
		<input type="checkbox" bind:checked={configData.task_checkpoint_enabled} />
		<span>{configData.task_checkpoint_enabled ? 'Enabled' : 'Disabled'}</span>
	</div>
</div>
<div class="setting-row">
	<label>Checkpoint Retention (days)</label>
	<input class="input" type="number" bind:value={configData.task_checkpoint_retention_days} min="0" max="3650" />
	<span class="hint">0 keeps checkpoint refs forever</span>
</div>
<div class="setting-row">
	<label>{$t('commonSettings.worktreeRetentionLabel')}</label>
	<input class="input" type="number" bind:value={configData.worktree_retention_days} min="0" max="3650" />
	<span class="hint">{$t('commonSettings.worktreeRetentionHint')}</span>
</div>
<div class="setting-row">
	<label>Max Context Pages</label>
	<input class="input" type="number" bind:value={configData.wiki_max_context_pages} min="1" max="20" />
</div>
<div class="setting-row">
	<label>Max Page Content Chars</label>
	<input class="input" type="number" bind:value={configData.wiki_max_page_content_chars} min="100" max="10000" step="100" />
</div>

<!-- Discord Notifications -->
<hr class="setting-divider" />
<div class="setting-section-title">Discord Notifications</div>
<div class="setting-row">
	<label>Enabled</label>
	<div class="toggle">
		<input type="checkbox" bind:checked={configData.discord_notifications_enabled} />
		<span>{configData.discord_notifications_enabled ? 'Enabled' : 'Disabled'}</span>
	</div>
</div>
<div class="setting-row column">
	<label>Webhook URL</label>
	<input class="input" type="text" bind:value={configData.discord_webhook_url} placeholder="https://discord.com/api/webhooks/..." />
	<span class="hint">{$t('commonSettings.discordWebhookHint')}</span>
</div>
<div class="setting-row">
	<label>Notify on Complete</label>
	<div class="toggle">
		<input type="checkbox" bind:checked={configData.discord_notify_on_complete} />
		<span>{configData.discord_notify_on_complete ? 'Enabled' : 'Disabled'}</span>
	</div>
</div>
<div class="setting-row">
	<label>Notify on Fail</label>
	<div class="toggle">
		<input type="checkbox" bind:checked={configData.discord_notify_on_fail} />
		<span>{configData.discord_notify_on_fail ? 'Enabled' : 'Disabled'}</span>
	</div>
</div>

<PushSettings {configData} />

<!-- Server Info -->
<hr class="setting-divider" />
<div class="setting-row readonly">
	<label>Server Host</label>
	<span class="mono">{configData.server_host}:{configData.server_port}</span>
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

	.setting-row.readonly {
		color: var(--text-secondary);
	}

	.setting-section {
		margin-top: 10px;
		padding-top: 22px;
		border-top: 1px solid var(--border-subtle);
		font-family: var(--font-mono);
		font-size: var(--fs-2xs);
		font-weight: 500;
		letter-spacing: var(--tracking-caps);
		text-transform: uppercase;
		color: var(--accent);
	}

	.setting-section-title {
		font-size: var(--fs-base);
		font-weight: 600;
		color: var(--text-primary);
		padding-top: 12px;
		margin-bottom: 4px;
	}

	.setting-divider {
		border: none;
		border-top: 1px solid var(--border);
		margin: 8px 0;
	}

	.toggle {
		display: flex;
		align-items: center;
		gap: 8px;
		cursor: pointer;
		font-weight: 400;
		min-width: 0;
	}

	/* Max Upload Size: number field + unit label, so the row keeps the same
	   label/field layout as the other rows. */
	.upload-size {
		display: flex;
		align-items: center;
		gap: 8px;
	}

	.upload-size .input {
		max-width: 110px;
		flex: none;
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
