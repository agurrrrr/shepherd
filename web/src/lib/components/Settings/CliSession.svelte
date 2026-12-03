<script>
	// Shows one running install or login of a provider CLI.
	import { onMount, onDestroy } from 'svelte';
	import { apiGet, apiPost, apiDelete } from '$lib/api.js';
	import { findLogin, decodeBase64 } from '$lib/cliTerminal.js';
	import { t, translate } from '$lib/i18n/index.js';

	/** @type {string} */
	export let sessionId;
	/** @type {'install' | 'login'} */
	export let kind;
	/** Called once, when the session ended. @type {() => void} */
	export let onEnd = () => {};
	/** Called when the user closes the panel. @type {() => void} */
	export let onClose = () => {};

	let host;
	let term;
	let fit;
	let resizeObserver;
	let destroyed = false;
	let live = false; // false while old output is drawn again
	let done = false;
	let result = '';
	let failed = false;
	let login = { url: '', code: '' };
	let text = '';
	let copied = '';
	let answer = '';
	let sending = false;
	let inputError = '';
	// Keystrokes go out one request at a time, so that they stay in order.
	let queue = '';
	let flushing = false;

	const decoder = new TextDecoder();
	const base = `/api/config/cli-sessions/${sessionId}`;

	onMount(async () => {
		// Loaded on demand: only this panel needs the terminal.
		const [{ Terminal }, { FitAddon }] = await Promise.all([
			import('@xterm/xterm'),
			import('@xterm/addon-fit'),
			import('@xterm/xterm/css/xterm.css')
		]);
		if (destroyed) return;
		term = new Terminal({
			fontSize: 13,
			fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
			convertEol: kind === 'install',
			disableStdin: kind === 'install',
			cursorBlink: kind === 'login',
			scrollback: 2000,
			theme: { background: '#000000' }
		});
		fit = new FitAddon();
		term.loadAddon(fit);
		term.open(host);
		if (kind === 'login') {
			term.onData((data) => {
				// The terminal answers questions in the output by itself. Do not
				// answer the old ones again when the panel opens a second time.
				if (live && !done) send(data);
			});
			term.onResize(({ cols, rows }) => apiPost(`${base}/resize`, { cols, rows }).catch(() => {}));
			apiPost(`${base}/resize`, { cols: term.cols, rows: term.rows }).catch(() => {});
		}
		fit.fit();
		resizeObserver = new ResizeObserver(() => fit.fit());
		resizeObserver.observe(host);
		poll();
	});

	onDestroy(() => {
		destroyed = true;
		resizeObserver?.disconnect();
		term?.dispose();
	});

	async function poll() {
		let offset = 0;
		let errors = 0;
		while (!destroyed && !done) {
			let res;
			try {
				res = await apiGet(`${base}?offset=${offset}`);
			} catch {
				res = null;
			}
			if (destroyed) return;
			if (!res?.success) {
				// The daemon can be restarting; then the session is gone (404).
				errors++;
				if (errors >= 5) return end(translate('cliSetup.lost'), true);
				await new Promise((r) => setTimeout(r, 1500));
				continue;
			}
			errors = 0;
			const out = res.data;
			const replay = offset === 0;
			offset = out.next;
			const bytes = decodeBase64(out.data);
			if (out.reset) {
				term.reset();
				text = '';
			}
			// Drop old output: only the newest link and code matter.
			text = (text + decoder.decode(bytes, { stream: true })).slice(-60000);
			if (kind === 'login') login = findLogin(text);
			await new Promise((r) => term.write(bytes, r));
			if (replay) live = true;
			if (out.done) {
				if (out.exit_code === 0 && !out.stopped) end(translate(`cliSetup.${kind}Done`), false);
				else if (out.stopped) end(translate('cliSetup.stopped') + (out.error ? ` (${out.error})` : ''), false);
				else end(translate('cliSetup.failed', { code: out.exit_code }) + (out.error ? ` (${out.error})` : ''), true);
			}
		}
	}

	function end(message, isError) {
		done = true;
		result = message;
		failed = isError;
		onEnd();
	}

	async function send(data) {
		queue += data;
		if (flushing) return;
		flushing = true;
		while (queue && !done) {
			const chunk = queue;
			queue = '';
			try {
				const res = await apiPost(`${base}/input`, { data: chunk });
				inputError = res?.success ? '' : res?.message || 'error';
			} catch (err) {
				inputError = err?.message || String(err);
			}
		}
		flushing = false;
	}

	// Sends the pasted code, then Enter. The pause matters: a menu program takes
	// text and Enter that arrive together as one paste and does not submit it.
	async function sendAnswer() {
		const value = answer.trim();
		if (!value) return;
		sending = true;
		answer = '';
		await send(value);
		await new Promise((r) => setTimeout(r, 300));
		await send('\r');
		sending = false;
	}

	async function stop() {
		try {
			await apiDelete(base);
		} catch {
			// The poll loop reports a lost session.
		}
	}

	async function copy(value, name) {
		try {
			await navigator.clipboard.writeText(value);
		} catch {
			// Plain http pages have no clipboard API.
			const area = document.createElement('textarea');
			area.value = value;
			document.body.appendChild(area);
			area.select();
			document.execCommand('copy');
			area.remove();
		}
		copied = name;
		setTimeout(() => (copied = ''), 1500);
	}
</script>

<div class="session">
	{#if kind === 'login' && !done}
		{#if login.url}
			<div class="step">
				<span>{$t('cliSetup.stepOpen')}</span>
				<a class="btn btn-sm btn-primary" href={login.url} target="_blank" rel="noopener noreferrer">{$t('cliSetup.openLink')}</a>
				<button type="button" class="btn btn-sm" onclick={() => copy(login.url, 'url')}>
					{copied === 'url' ? $t('cliSetup.copied') : $t('cliSetup.copyLink')}
				</button>
			</div>
			{#if login.code}
				<div class="step">
					<span>{$t('cliSetup.stepCode')}</span>
					<code class="code">{login.code}</code>
					<button type="button" class="btn btn-sm" onclick={() => copy(login.code, 'code')}>
						{copied === 'code' ? $t('cliSetup.copied') : $t('cliSetup.copyCode')}
					</button>
				</div>
			{/if}
		{:else}
			<p class="hint">{$t('cliSetup.waitLink')}</p>
		{/if}
	{/if}

	<div class="term" bind:this={host}></div>

	{#if kind === 'login' && !done}
		<form class="step" onsubmit={(e) => { e.preventDefault(); sendAnswer(); }}>
			<input class="input answer" type="text" autocomplete="off" spellcheck="false" bind:value={answer} placeholder={$t('cliSetup.answerPlaceholder')} />
			<button type="submit" class="btn btn-sm" disabled={sending || !answer.trim()}>{$t('cliSetup.send')}</button>
		</form>
		<div class="step keys">
			<button type="button" class="btn btn-sm" aria-label="Up" onclick={() => send('\x1b[A')}>↑</button>
			<button type="button" class="btn btn-sm" aria-label="Down" onclick={() => send('\x1b[B')}>↓</button>
			<button type="button" class="btn btn-sm" onclick={() => send('\r')}>Enter</button>
			<button type="button" class="btn btn-sm" onclick={() => send('\x1b')}>Esc</button>
		</div>
		{#if inputError}<p class="result failed" role="alert">{inputError}</p>{/if}
	{/if}

	{#if result}<p class="result" class:failed role="status">{result}</p>{/if}
	<div class="step">
		{#if done}
			<button type="button" class="btn btn-sm" onclick={onClose}>{$t('cliSetup.close')}</button>
		{:else}
			<button type="button" class="btn btn-sm btn-danger" onclick={stop}>
				{kind === 'login' ? $t('cliSetup.endLogin') : $t('cliSetup.stopInstall')}
			</button>
		{/if}
	</div>
</div>

<style>
	.session {
		display: flex;
		flex-direction: column;
		gap: 12px;
		flex: 1 1 100%;
		min-width: 0;
	}

	.term {
		height: 340px;
		padding: 8px;
		background: #000;
		border: 1px solid var(--border-strong);
		overflow: hidden;
	}

	.step {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 12px;
		font-size: var(--fs-sm);
	}

	.answer {
		flex: 1 1 200px;
		min-width: 0;
	}

	.code {
		font-size: var(--fs-lg);
		letter-spacing: 0.08em;
		user-select: all;
	}

	.hint,
	.result {
		margin: 0;
		font-size: var(--fs-sm);
		color: var(--text-secondary);
	}

	.result.failed {
		color: var(--danger-text);
	}
</style>
