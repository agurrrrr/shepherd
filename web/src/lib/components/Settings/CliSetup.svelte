<script>
	// Install button and account login of one provider CLI.
	import { onMount } from 'svelte';
	import CliSession from './CliSession.svelte';
	import { apiGet, apiPost } from '$lib/api.js';
	import { t, translate } from '$lib/i18n/index.js';

	/** @type {'claude' | 'opencode' | 'pi' | 'grok' | 'codex' | 'antigravity'} */
	export let provider;
	/** Product name, e.g. "Codex". */
	export let label;

	let status = null;
	let checking = false;
	let error = '';
	let method = '';
	let starting = false;
	/** @type {{ id: string, kind: 'install' | 'login' } | null} */
	let session = null;
	let running = false;

	onMount(check);

	async function check() {
		checking = true;
		error = '';
		try {
			const res = await apiGet(`/api/config/cli/${provider}/status`);
			if (res?.success) {
				status = res.data;
				if (!status.methods.some((m) => m.id === method)) method = status.methods[0]?.id || '';
				// A page reload must not lose a running install or login.
				if (status.active && !session) {
					session = status.active;
					running = true;
				}
			} else {
				error = res?.message || translate('cliSetup.checkFailed');
			}
		} catch (err) {
			error = err?.message || String(err);
		} finally {
			checking = false;
		}
	}

	async function start(kind, body) {
		starting = true;
		error = '';
		try {
			const res = await apiPost(`/api/config/cli/${provider}/${kind}`, body);
			if (res?.success) {
				session = res.data;
				running = true;
			} else {
				error = res?.message || 'error';
			}
		} catch (err) {
			error = err?.message || String(err);
		} finally {
			starting = false;
		}
	}

	function install() {
		if (!confirm(translate('cliSetup.confirmInstall', { name: label, command: status.install_command }))) return;
		start('install', {});
	}

	function onEnd() {
		running = false;
		check();
	}
</script>

<div class="cli-setup">
	<div class="line">
		<span class="name">{$t('cliSetup.program')}</span>
		{#if !status}
			<span class="muted">{checking ? $t('cliSetup.checking') : '—'}</span>
		{:else if status.installed}
			<span class="badge badge-completed">{$t('cliSetup.installed')}</span>
			<span class="muted">{status.version} · {status.path}</span>
		{:else}
			<span class="badge badge-stopped">{$t('cliSetup.notInstalled')}</span>
			<button type="button" class="btn btn-sm btn-primary" onclick={install} disabled={starting || running}>
				{$t('cliSetup.install', { name: label })}
			</button>
		{/if}
		<button type="button" class="btn btn-sm check" onclick={check} disabled={checking}>
			{checking ? $t('cliSetup.checking') : $t('cliSetup.check')}
		</button>
	</div>

	{#if status?.installed}
		<div class="line">
			<span class="name">{$t('cliSetup.account')}</span>
			{#if status.login_state === 'in'}
				<span class="badge badge-completed">{$t('cliSetup.loggedIn')}</span>
				{#if status.account}<span class="muted">{status.account}</span>{/if}
			{:else if status.login_state === 'out'}
				<span class="badge badge-stopped">{$t('cliSetup.loggedOut')}</span>
			{:else}
				<span class="badge badge-idle">{$t('cliSetup.loginUnknown')}</span>
			{/if}
		</div>
		{#if status.methods.length}
			<div class="line">
				<span class="name"></span>
				{#if status.methods.length > 1}
					<select class="input" bind:value={method} disabled={running} aria-label={$t('cliSetup.method')}>
						{#each status.methods as m}<option value={m.id}>{m.label}</option>{/each}
					</select>
				{:else}
					<span class="muted">{status.methods[0].label}</span>
				{/if}
				<button type="button" class="btn btn-sm" class:btn-primary={status.login_state !== 'in'} onclick={() => start('login', { method })} disabled={starting || running}>
					{status.login_state === 'in' ? $t('cliSetup.loginAgain') : $t('cliSetup.login')}
				</button>
			</div>
		{:else}
			<p class="muted">{$t('cliSetup.manual')} <code>{status.manual_command}</code></p>
		{/if}
		{#if provider === 'antigravity' && running}<p class="muted">{$t('cliSetup.antigravityHint')}</p>{/if}
		{#if provider === 'opencode' && status.login_state === 'out'}<p class="muted">{$t('cliSetup.opencodeHint')}</p>{/if}
	{/if}

	{#if error}<p class="error" role="alert">{error}</p>{/if}

	{#if session}
		{#key session.id}
			<CliSession sessionId={session.id} kind={session.kind} {onEnd} onClose={() => (session = null)} />
		{/key}
	{/if}
</div>

<style>
	.cli-setup {
		display: flex;
		flex-direction: column;
		gap: 12px;
		padding: 12px 14px;
		border: 1px solid var(--border);
		margin-bottom: 8px;
		min-width: 0;
	}

	.line {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 8px 12px;
		min-width: 0;
	}

	.name {
		flex: 0 0 80px;
		font-size: var(--fs-sm);
		font-weight: 500;
	}

	.check {
		margin-left: auto;
	}

	.line .input {
		flex: 0 1 300px;
		min-width: 0;
	}

	.muted {
		margin: 0;
		font-size: var(--fs-xs);
		color: var(--text-secondary);
		overflow-wrap: anywhere;
	}

	.error {
		margin: 0;
		font-size: var(--fs-sm);
		color: var(--danger-text);
	}

	@media (max-width: 768px) {
		.name:empty {
			display: none;
		}
	}
</style>
