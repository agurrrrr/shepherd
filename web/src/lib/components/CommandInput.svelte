<script>
	import { apiPost, apiGet, apiUpload } from '$lib/api.js';
	import { t, translate } from '$lib/i18n/index.js';
	import { compressImageFile } from '$lib/imageCompress.js';
	import { getUploadLimitBytes, formatBytes } from '$lib/uploadLimit.js';
	import Icon from './Icon.svelte';

	// `thinking`: tri-state — true/false override the server default, null means
	// "do not include the field" so the server applies opencode_thinking_default.
	// `runningSheepName`: the sheep running the active conversation's task (#11)
	// — prompt injection targets it; a new task carries no sheep and the
	// processor assigns one from the project's defaults.
	// `threadId` (#21): the active conversation. New tasks join it and Stop
	// only cancels that conversation's running task.
	// `onSubmitted`: called after a task is accepted, so the parent refetches
	// the thread list (a queued task changes another thread's pending count
	// and the server emits no event for creation).
	let { projectName = '', threadId = null, runningSheepName = '', isWorking = false, thinking = null, onSubmitted = () => {} } = $props();

	let prompt = $state('');
	let loading = $state(false);
	let stopping = $state(false);
	let injectMode = $state(false);
	let lastResult = $state(null);
	let attachedFiles = $state([]);
	let fileInputEl = $state(null);
	let fieldEl = $state(null);

	// A textarea placeholder can't ellipsize, so phones get a shorter hint.
	let compact = $state(false);
	$effect(() => {
		const mq = window.matchMedia('(max-width: 640px)');
		compact = mq.matches;
		const onChange = (e) => (compact = e.matches);
		mq.addEventListener('change', onChange);
		return () => mq.removeEventListener('change', onChange);
	});

	let placeholder = $derived.by(() => {
		if (injectMode) return $t('console.placeholder.inject');
		if (projectName) return compact ? 'Send a task…' : `Send a task to ${projectName}…`;
		return 'Send a task…';
	});
	let hasAttachments = $derived(attachedFiles.length > 0);
	// A task needs a project; the processor assigns an idle sheep (#11).
	let canSend = $derived(!!projectName);

	function openFilePicker() {
		fileInputEl?.click();
	}

	let attachSeq = 0;

	/**
	 * Attach one file. Images are compressed in the browser first (JPEG q90,
	 * longest side capped) so a big screenshot stays under the server's per-file
	 * limit and costs fewer tokens downstream. The size check runs on the
	 * compressed result, so only files still too large afterwards are rejected.
	 * The limit comes from the daemon's `max_upload_mb` setting, read per attach,
	 * so a settings change applies without a reload.
	 */
	async function attachFile(file) {
		const limitBytes = getUploadLimitBytes();
		const isImage = file.type.startsWith('image/');
		const stored = isImage ? await compressImageFile(file, limitBytes) : file;

		if (stored.size > limitBytes) {
			lastResult = {
				success: false,
				message: translate(
					stored !== file ? 'command.imageStillTooLarge' : 'command.fileTooLarge',
					{ name: stored.name, size: formatBytes(limitBytes) }
				)
			};
			return;
		}

		const id = ++attachSeq;
		attachedFiles = [...attachedFiles, { id, file: stored, originalSize: file.size, preview: null }];

		if (isImage) {
			const reader = new FileReader();
			reader.onload = (ev) => {
				attachedFiles = attachedFiles.map((a) => (a.id === id ? { ...a, preview: ev.target.result } : a));
			};
			reader.readAsDataURL(stored);
		}
	}

	function handleFileSelect(e) {
		const files = Array.from(e.target.files || []);
		for (const f of files) attachFile(f);
		// Reset input so same file can be re-selected
		e.target.value = '';
	}

	function handlePaste(e) {
		if (!projectName) return;
		const items = e.clipboardData?.items;
		if (!items) return;

		for (const item of items) {
			if (item.type.startsWith('image/')) {
				e.preventDefault();
				const blob = item.getAsFile();
				if (!blob) continue;
				const ext = blob.type.split('/')[1] || 'png';
				const file = new File([blob], `clipboard-${Date.now()}.${ext}`, { type: blob.type });
				attachFile(file);
				break;
			}
		}
	}

	function removeFile(index) {
		attachedFiles = attachedFiles.filter((_, i) => i !== index);
	}

	function formatSize(bytes) {
		if (bytes < 1024) return bytes + 'B';
		if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + 'KB';
		return (bytes / (1024 * 1024)).toFixed(1) + 'MB';
	}

	// Tooltip shown when the browser re-compressed an image before upload.
	function compressedNote(a) {
		if (!a.originalSize || a.originalSize <= a.file.size) return '';
		return $t('command.compressed', { from: formatSize(a.originalSize), to: formatSize(a.file.size) });
	}

	async function handleKeydown(e) {
		if (e.key !== 'Enter') return;
		if (e.shiftKey) return; // Shift+Enter = newline
		e.preventDefault();
		await submit();
	}

	function autosize() {
		if (!fieldEl) return;
		fieldEl.style.height = 'auto';
		fieldEl.style.height = Math.min(fieldEl.scrollHeight, 160) + 'px';
	}

	async function submit() {
		if (loading) return;
		// Without a project there is no task target; the processor assigns an
		// idle sheep (#11), and the shepherd console (/shepherd) handles
		// free-form instructions instead.
		if (!projectName) return;
		if (!prompt.trim() && !hasAttachments) return;

		// Inject mode: send via inject API instead of creating a new task
		if (injectMode && projectName && runningSheepName) {
			await handleInject();
			return;
		}

		loading = true;
		lastResult = null;
		const text = prompt;
		prompt = '';
		// Reset textarea height
		if (fieldEl) fieldEl.style.height = 'auto';
		const filesToUpload = [...attachedFiles];
		attachedFiles = [];
		injectMode = false;

		try {
			let finalPrompt = text;

			// Upload files first if any
			if (filesToUpload.length > 0 && projectName) {
				const formData = new FormData();
				formData.append('project_name', projectName);
				for (const a of filesToUpload) {
					formData.append('files', a.file);
				}
				const uploadRes = await apiUpload('/api/upload', formData);
				if (!uploadRes?.success) {
					lastResult = { success: false, message: uploadRes?.message || 'Upload failed' };
					loading = false;
					return;
				}
				const paths = uploadRes.data.files.map(f => f.path);
				const attachBlock = '[Attached files]\n' + paths.map(p => '- ' + p).join('\n') + '\n\n';
				finalPrompt = attachBlock + text;
			}

			let result;
			// No sheep_name (#11): the task is unassigned and the processor
			// picks an idle sheep from the project's default provider/model.
			const taskBody = {
				prompt: finalPrompt,
				project_name: projectName
			};
			if (threadId) {
				taskBody.thread_id = threadId;
			}
			if (thinking !== null) {
				taskBody.thinking = !!thinking;
			}
			result = await apiPost('/api/tasks', taskBody);
			lastResult = result;
			if (result?.success) onSubmitted();
		} catch (err) {
			lastResult = { success: false, message: err.message || 'Request failed' };
		} finally {
			loading = false;
		}
	}

	async function handleInject() {
		const text = prompt.trim();
		if (!text || loading || stopping || !runningSheepName) return;

		loading = true;
		lastResult = null;
		const savedPrompt = text;
		prompt = '';
		if (fieldEl) fieldEl.style.height = 'auto';
		injectMode = false;

		try {
			const res = await apiPost(`/api/sheep/${encodeURIComponent(runningSheepName)}/inject`, { prompt: savedPrompt });
			if (res?.success) {
				lastResult = { success: true, data: {}, message: translate('command.injected') };
			} else {
				lastResult = { success: false, message: res?.message || translate('console.injectFailed') };
			}
		} catch (err) {
			lastResult = { success: false, message: err.message || translate('command.injectRequestFailed') };
		} finally {
			loading = false;
		}
	}

	async function handleStop() {
		if (stopping || !projectName) return;
		stopping = true;
		lastResult = null;

		try {
			// #21: stop only the active conversation's running task.
			const threadQuery = threadId ? `&thread=${encodeURIComponent(threadId)}` : '';
			const tasksRes = await apiGet(`/api/tasks?project=${encodeURIComponent(projectName)}${threadQuery}&status=running&limit=1`);
			const runningTask = tasksRes?.data?.[0];
			if (!runningTask) {
				lastResult = { success: false, message: 'No running task found' };
				return;
			}
			const res = await apiPost(`/api/tasks/${runningTask.id}/stop`, {});
			if (res?.success) {
				lastResult = { success: true, data: {}, message: `Task #${runningTask.id} stopped` };
			} else {
				lastResult = { success: false, message: res?.message || 'Failed to stop task' };
			}
		} catch (err) {
			lastResult = { success: false, message: err.message || 'Stop request failed' };
		} finally {
			stopping = false;
		}
	}
</script>

<!-- Attachment previews above input -->
{#if hasAttachments}
	<div class="attachments-bar">
		{#each attachedFiles as a, i}
			<div class="attachment-chip">
				{#if a.preview}
					<img src={a.preview} alt={a.file.name} class="attachment-thumb" />
				{:else}
					<span class="attachment-file-icon"><Icon name="file-text" size={14} /></span>
				{/if}
				<span class="attachment-name">{a.file.name}</span>
				<span class="attachment-size mono" title={compressedNote(a)}>{formatSize(a.file.size)}</span>
				<button class="attachment-remove" onclick={() => removeFile(i)} title="Remove" aria-label="Remove {a.file.name}">
					<Icon name="x" size={12} />
				</button>
			</div>
		{/each}
	</div>
{/if}

<div class="command-input" class:inject={injectMode} class:busy={loading}>
	{#if projectName}
		<button class="btn-attach" onclick={openFilePicker} title="Attach file" aria-label="Attach file" disabled={loading}>
			<Icon name="paperclip" size={17} stroke={1.8} />
		</button>
		<input
			type="file"
			multiple
			class="file-input-hidden"
			bind:this={fileInputEl}
			onchange={handleFileSelect}
			accept="image/*,.txt,.md,.json,.yaml,.yml,.csv,.log,.py,.js,.go,.rs,.java,.c,.cpp,.h,.ts,.svelte,.html,.css,.sql,.sh,.toml,.xml,.pdf"
		/>
	{:else}
		<span class="prompt-glyph" aria-hidden="true">
			<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><polyline points="7 6 13 12 7 18"/><line x1="15" y1="18" x2="19" y2="18"/></svg>
		</span>
	{/if}
	<textarea
		class="command-field"
		bind:this={fieldEl}
		bind:value={prompt}
		onkeydown={handleKeydown}
		onpaste={handlePaste}
		oninput={autosize}
		{placeholder}
		aria-label={injectMode ? $t('console.aria.injectMode') : 'Command'}
		disabled={loading}
		rows="1"
	></textarea>
	<div class="command-actions">
		{#if !prompt && !loading && !isWorking}
			<span class="hint" aria-hidden="true"><kbd>↵</kbd> send <kbd>⇧↵</kbd> newline</span>
		{/if}
		{#if isWorking}
			<button
				class="btn btn-sm btn-live btn-inject"
				class:active={injectMode}
				onclick={() => { injectMode = !injectMode; fieldEl?.focus(); }}
				disabled={loading || stopping}
				aria-pressed={injectMode}
				title={$t('command.injectTitle')}
			>
				<Icon name="message-square" size={13} />
				{$t('console.inject')}
			</button>
			<button class="btn btn-sm btn-danger btn-stop" onclick={handleStop} disabled={stopping} title="Stop the running task">
				<Icon name="square" size={11} stroke={2.6} />
				{stopping ? 'Stopping…' : 'Stop'}
			</button>
		{/if}
		<button
			class="send"
			class:ready={canSend && (!!prompt.trim() || hasAttachments)}
			onclick={submit}
			disabled={loading || !canSend || (!prompt.trim() && !hasAttachments)}
			aria-label={injectMode ? 'Send instruction' : 'Send'}
			title={injectMode ? 'Send instruction' : 'Send (Enter)'}
		>
			{#if loading}
				<span class="spinner" aria-hidden="true"></span>
			{:else}
				<Icon name="arrow-up-right" size={16} stroke={2.2} />
			{/if}
		</button>
	</div>
</div>
{#if lastResult?.message && !lastResult?.success}
	<p class="command-status error" role="alert">{lastResult.message}</p>
{:else if lastResult?.success && lastResult?.message}
	<p class="command-status success" role="status">{lastResult.message}</p>
{/if}

<style>
	.file-input-hidden {
		display: none;
	}

	.command-input {
		display: flex;
		align-items: flex-end;
		gap: 6px;
		min-height: 48px;
		padding: 6px 6px 6px 8px;
		border-radius: 0;
		/* Field rule from app.css layer 3: black well, 3px grey ring (inset
		   here, so it never collides with the card bevel around it). */
		background: var(--bg-input);
		box-shadow: inset 0 0 0 3px var(--hi);
	}

	/* The textarea drops its own outline; the whole field carries focus. */
	.command-input:focus-within {
		outline: 3px solid var(--highlight);
		outline-offset: 4px;
	}

	.command-input.inject {
		box-shadow: inset 0 0 0 3px var(--live);
	}

	.prompt-glyph,
	.btn-attach {
		flex-shrink: 0;
		display: grid;
		place-items: center;
		width: 36px;
		height: 36px;
		color: var(--accent);
	}

	.btn-attach {
		border: none;
		border-radius: 0;
		background: none;
		color: var(--text-tertiary);
		cursor: pointer;
	}

	.btn-attach:hover {
		color: var(--highlight);
		background: var(--bg-2);
	}

	.btn-attach:disabled {
		opacity: 0.4;
		cursor: not-allowed;
	}

	.command-field {
		flex: 1;
		min-width: 0;
		min-height: 36px;
		max-height: 160px;
		padding: 8px 4px;
		border: none;
		border-radius: 0;
		background: transparent;
		box-shadow: none;
		color: var(--text-primary);
		font-family: var(--font-sans);
		font-size: var(--fs-md);
		line-height: 20px;
		letter-spacing: 0;
		resize: none;
		overflow-y: auto;
		outline: none;
	}

	.command-field:hover,
	.command-field:focus {
		border: none;
		box-shadow: none;
	}

	.command-field::placeholder {
		color: var(--text-tertiary);
	}

	/* Keep the hint on one line — a wrapped hint is clipped by the one-row
	   field. Only applies while empty, so typed text still wraps. */
	.command-field:placeholder-shown {
		white-space: nowrap;
		overflow: hidden;
	}

	.command-field:disabled {
		opacity: 0.6;
	}

	.command-actions {
		flex-shrink: 0;
		display: flex;
		align-items: center;
		gap: 6px;
		height: 36px;
	}

	.hint {
		display: inline-flex;
		align-items: center;
		gap: 5px;
		margin-right: 6px;
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
		white-space: nowrap;
	}

	.hint kbd + kbd,
	.hint kbd:nth-of-type(2) {
		margin-left: 6px;
	}

	.btn-inject.active {
		background: var(--live);
		color: #000;
	}

	.send {
		display: grid;
		place-items: center;
		width: 36px;
		height: 36px;
		border: 0;
		border-radius: 0;
		background: var(--p-dgray);
		color: var(--text-tertiary);
		cursor: pointer;
	}

	/* Primary when there is something to send: pink, black glyph, bevel */
	.send.ready {
		background: var(--accent);
		color: #000;
		box-shadow: var(--px-bevel-btn);
	}

	.inject .send.ready {
		background: var(--live);
		color: #000;
	}

	.send.ready:hover {
		background: var(--accent-hover);
	}

	.inject .send.ready:hover {
		background: var(--live-hover);
	}

	.send.ready:active:not(:disabled) {
		transform: translateY(3px);
	}

	.send:disabled {
		cursor: default;
	}

	.send:disabled:not(.ready) {
		opacity: 0.7;
	}

	.spinner {
		width: 14px;
		height: 14px;
		border-radius: 0;
		border: 2px solid transparent;
		border-top-color: currentColor;
		border-left-color: currentColor;
		animation: spin 800ms steps(4) infinite;
	}

	.command-status {
		margin: 8px 4px 0;
		font-size: var(--fs-xs);
		color: var(--text-secondary);
	}

	.command-status.success {
		color: var(--success);
	}

	.command-status.error {
		color: var(--danger-text);
	}

	/* Attachments */
	.attachments-bar {
		display: flex;
		gap: 6px;
		flex-wrap: wrap;
		margin-bottom: 8px;
	}

	.attachment-chip {
		display: flex;
		align-items: center;
		gap: 6px;
		padding: 4px 6px 4px 4px;
		border: 0;
		border-radius: 0;
		background: var(--bg-3);
		box-shadow: inset 0 0 0 2px #000;
		font-size: var(--fs-2xs);
		animation: rise-in var(--dur-2) var(--ease-out) backwards;
	}

	.attachment-thumb {
		width: 26px;
		height: 26px;
		object-fit: cover;
		border-radius: 0;
	}

	.attachment-file-icon {
		display: grid;
		place-items: center;
		width: 26px;
		height: 26px;
		border-radius: 0;
		background: var(--bg-4);
		color: var(--text-secondary);
	}

	.attachment-name {
		max-width: 140px;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		color: var(--text-primary);
	}

	.attachment-size {
		color: var(--text-tertiary);
	}

	.attachment-remove {
		display: grid;
		place-items: center;
		width: 18px;
		height: 18px;
		border: none;
		border-radius: 0;
		background: none;
		color: var(--text-tertiary);
		cursor: pointer;
	}

	.attachment-remove:hover {
		color: var(--danger-text);
		background: var(--danger-soft);
	}

	@media (max-width: 768px) {
		.command-field {
			font-size: var(--fs-md);
		}

		.hint {
			display: none;
		}

		.btn-attach,
		.send {
			width: 40px;
			height: 40px;
		}

		.command-actions {
			height: 40px;
		}

		.attachment-thumb {
			width: 32px;
			height: 32px;
		}
	}
</style>
