<script>
	import { tick } from 'svelte';
	import { t } from '$lib/i18n/index.js';
	import Icon from './Icon.svelte';

	// Conversation tab row inside the project screen's Live Output tab (#21).
	// One tab per open thread: title (issue threads carry the issue number),
	// running/waiting/idle status, unread-output badge, merge-state badge.
	// "New conversation" opens a thread via POST and the parent switches to it.
	// Rename and close act on the active tab through PATCH; when the server
	// refuses (running/pending tasks, default or shepherd thread) the reason is
	// shown under the row. Closed threads reopen from the closed menu.
	//
	// threads: open threads (thread JSON + `unread` from the buffer store).
	// closedThreads: closed threads.
	// activeId: active thread id.
	// onRename/onClose/onReopen resolve to an error string or null; the row
	// shows a non-null result itself.
	// onMergeBadge opens the merge status card for a thread (#22); the parent
	// also selects that thread so the card describes what was clicked.
	let {
		threads = [],
		closedThreads = [],
		activeId = null,
		onChange = () => {},
		onCreate = () => {},
		onRename = async () => null,
		onClose = async () => null,
		onReopen = async () => null,
		onMergeBadge = () => {}
	} = $props();

	let editingId = $state(null);
	let editTitle = $state('');
	let editEl = $state(null);
	let showClosed = $state(false);
	let actionError = $state('');
	let busy = $state(false);
	let tabsEl = $state(null);

	const activeThread = $derived(threads.find((t) => t.id === activeId) || null);

	function threadLabel(th) {
		if (th.title) return th.title;
		if (th.kind === 'default') return $t('threads.defaultTitle');
		if (th.kind === 'issue') return $t('threads.issueTitle', { id: th.issue_id });
		return $t('threads.untitled');
	}

	function statusKey(th) {
		if (th.running_task_id) return 'threads.status.running';
		if (th.pending_count > 0) return 'threads.status.pending';
		return 'threads.status.idle';
	}

	function onKeydown(e) {
		if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return;
		const i = threads.findIndex((t) => t.id === activeId);
		const next = threads[(i + (e.key === 'ArrowRight' ? 1 : -1) + threads.length) % threads.length];
		if (!next) return;
		e.preventDefault();
		onChange(next.id);
		tick().then(() => document.getElementById(`threadtab-${next.id}`)?.focus());
	}

	function startRename() {
		if (!activeThread) return;
		editingId = activeThread.id;
		editTitle = activeThread.title || '';
		tick().then(() => {
			editEl?.focus();
			editEl?.select();
		});
	}

	function cancelRename() {
		editingId = null;
	}

	async function saveRename() {
		if (editingId == null || busy) return;
		const id = editingId;
		const title = editTitle.trim();
		const thread = threads.find((t) => t.id === id);
		editingId = null;
		if (!title || (thread && title === thread.title)) return;
		busy = true;
		actionError = (await onRename(id, title)) || '';
		busy = false;
	}

	async function create() {
		if (busy) return;
		busy = true;
		actionError = (await onCreate()) || '';
		busy = false;
	}

	async function closeActive() {
		if (!activeThread || busy) return;
		busy = true;
		actionError = (await onClose(activeThread.id)) || '';
		busy = false;
	}

	async function reopen(id) {
		if (busy) return;
		busy = true;
		actionError = (await onReopen(id)) || '';
		busy = false;
		showClosed = false;
	}
</script>

<div class="thread-tabs-bar">
	<nav class="thread-tabs" role="tablist" aria-label={$t('threads.tabsAria')} bind:this={tabsEl} onkeydown={onKeydown}>
		{#each threads as th (th.id)}
			<div class="thread-tab-wrap" class:active={th.id === activeId}>
				<button
					id="threadtab-{th.id}"
					type="button"
					class="thread-tab"
					role="tab"
					aria-selected={th.id === activeId}
					tabindex={th.id === activeId ? 0 : -1}
					onclick={() => onChange(th.id)}
					title={threadLabel(th)}
				>
					<span class="tt-dot" class:running={!!th.running_task_id} class:pending={!th.running_task_id && th.pending_count > 0} aria-label={$t(statusKey(th))}></span>
					<span class="tt-title">{threadLabel(th)}</span>
					{#if th.kind === 'issue' && th.issue_id}
						<span class="tt-issue mono num">#{th.issue_id}</span>
					{/if}
				</button>
				{#if th.merge_state && th.merge_state !== 'none'}
					<button
						type="button"
						class="tt-merge {th.merge_state}"
						onclick={() => onMergeBadge(th)}
						title={$t('threads.merge.badgeTitle')}
					>{$t(`threads.merge.${th.merge_state}`)}</button>
				{/if}
				{#if th.unread > 0}
					<span class="tt-unread mono num" aria-label={$t('threads.unreadAria', { count: th.unread })}>{th.unread > 99 ? '99+' : th.unread}</span>
				{/if}
			</div>
		{/each}
		{#if editingId != null}
			<span class="tt-rename-editor">
				<input
					class="input tt-rename-input"
					type="text"
					bind:this={editEl}
					bind:value={editTitle}
					maxlength={120}
					aria-label={$t('threads.renameAria')}
					onkeydown={(e) => {
						if (e.key === 'Enter') { e.preventDefault(); saveRename(); }
						if (e.key === 'Escape') { e.preventDefault(); cancelRename(); }
					}}
					onblur={saveRename}
				/>
			</span>
		{:else if threads.length === 0}
			<span class="tt-empty text-muted">{$t('threads.empty')}</span>
		{/if}
	</nav>

	<div class="thread-tab-tools">
		{#if activeThread && editingId == null}
			<button class="btn btn-xs tool-btn" onclick={startRename} disabled={busy} title={$t('threads.rename')} aria-label={$t('threads.rename')}>
				<Icon name="edit" size={12} />
			</button>
			<button class="btn btn-xs tool-btn" onclick={closeActive} disabled={busy} title={$t('threads.close')} aria-label={$t('threads.close')}>
				<Icon name="x" size={12} stroke={2.2} />
			</button>
		{/if}
		<button class="btn btn-xs btn-primary" onclick={create} disabled={busy} title={$t('threads.newConversation')} aria-label={$t('threads.newConversation')}>
			<Icon name="plus" size={12} stroke={2.2} />
			<span class="tool-label">{$t('threads.newConversation')}</span>
		</button>
		{#if closedThreads.length > 0}
			<button class="btn btn-xs tool-btn" onclick={() => { showClosed = !showClosed; }} aria-expanded={showClosed} title={$t('threads.closedMenu')} aria-label={$t('threads.closedMenu')}>
				<Icon name="chevron-down" size={12} />
				<span class="tt-closed-count mono num">{closedThreads.length}</span>
			</button>
			{#if showClosed}
				<div class="tt-closed-menu card">
					{#each closedThreads as th (th.id)}
						<div class="tt-closed-row">
							<span class="tt-title">{threadLabel(th)}</span>
							<button class="btn btn-xs" onclick={() => reopen(th.id)} disabled={busy}>
								<Icon name="refresh-cw" size={11} />
								{$t('threads.reopen')}
							</button>
						</div>
					{/each}
				</div>
			{/if}
		{/if}
	</div>
</div>
{#if actionError}
	<div class="thread-tab-error" role="alert">
		<Icon name="alert-triangle" size={13} />
		<span>{actionError}</span>
		<button class="tool-btn-x" onclick={() => { actionError = ''; }} aria-label="Dismiss" title="Dismiss"><Icon name="x" size={11} stroke={2.2} /></button>
	</div>
{/if}

<style>
	.thread-tabs-bar {
		position: relative;
		display: flex;
		align-items: center;
		gap: 8px;
		flex-shrink: 0;
		margin-bottom: 10px;
		min-width: 0;
	}

	.thread-tabs {
		display: flex;
		gap: 4px;
		flex: 1;
		min-width: 0;
		overflow-x: auto;
		scrollbar-width: none;
		-webkit-overflow-scrolling: touch;
		box-shadow: inset 0 -2px 0 0 var(--lo);
	}

	.thread-tabs::-webkit-scrollbar {
		display: none;
	}

	.thread-tab-wrap {
		display: inline-flex;
		align-items: center;
		gap: 0;
		flex-shrink: 0;
		max-width: 220px;
		border-radius: 0;
	}

	.thread-tab-wrap:hover {
		background: var(--bg-2);
	}

	.thread-tab-wrap.active {
		background: var(--bg-2);
		box-shadow: inset 0 -2px 0 0 var(--highlight);
	}

	.thread-tab {
		display: inline-flex;
		align-items: center;
		gap: 6px;
		padding: 6px 10px;
		border: none;
		background: none;
		color: var(--text-secondary);
		font-size: var(--fs-xs);
		white-space: nowrap;
		min-width: 0;
		cursor: pointer;
		border-radius: 0;
	}

	.thread-tab-wrap.active .thread-tab {
		color: var(--highlight);
	}

	.thread-tab:focus-visible {
		outline-offset: -3px;
	}

	.tt-merge:focus-visible {
		outline-offset: -2px;
	}

	.tt-title {
		overflow: hidden;
		text-overflow: ellipsis;
	}

	.tt-dot {
		width: 6px;
		height: 6px;
		flex-shrink: 0;
		background: var(--text-tertiary);
	}

	.tt-dot.pending {
		background: var(--warning);
	}

	.tt-dot.running {
		background: var(--success);
		animation: tt-pulse 1.2s steps(2) infinite;
	}

	@keyframes tt-pulse {
		50% { opacity: 0.35; }
	}

	.tt-issue {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
	}

	.tt-merge {
		font-size: var(--fs-2xs);
		padding: 0 5px;
		line-height: 15px;
		border: none;
		background: var(--bg-1);
		box-shadow: var(--px-ring);
		color: var(--text-secondary);
		flex-shrink: 0;
	}

	.tt-merge.merged {
		color: var(--success);
	}

	.tt-merge.pending {
		color: var(--warning);
	}

	.tt-merge.conflict {
		color: var(--danger-text);
	}

	.tt-unread {
		font-size: var(--fs-2xs);
		color: var(--danger-text);
		background: #000;
		padding: 0 5px;
		line-height: 15px;
	}

	.tt-rename-editor {
		display: inline-flex;
		flex-shrink: 0;
	}

	.tt-empty {
		font-size: var(--fs-xs);
		padding: 6px 4px;
		white-space: nowrap;
	}

	.tt-rename-input {
		height: 28px;
		font-size: var(--fs-xs);
		padding: 2px 8px;
		width: 180px;
	}

	.thread-tab-tools {
		display: flex;
		align-items: center;
		gap: 6px;
		flex-shrink: 0;
	}

	.tool-btn {
		padding: 5px 7px;
	}

	.tt-closed-count {
		font-size: var(--fs-2xs);
	}

	.tt-closed-menu {
		position: absolute;
		right: 0;
		top: 100%;
		z-index: 30;
		margin-top: 4px;
		padding: 8px;
		min-width: 220px;
		max-width: 320px;
		display: flex;
		flex-direction: column;
		gap: 6px;
		background: var(--bg-2);
		box-shadow: var(--px-ring), var(--px-bevel), var(--shadow-2);
	}

	.tt-closed-row {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 8px;
		font-size: var(--fs-xs);
	}

	.thread-tab-error {
		display: flex;
		align-items: center;
		gap: 8px;
		flex-shrink: 0;
		margin-bottom: 8px;
		padding: 6px 10px;
		font-size: var(--fs-xs);
		color: var(--danger-text);
		background: var(--bg-2);
		box-shadow: var(--px-ring);
	}

	.thread-tab-error span {
		flex: 1;
		min-width: 0;
	}

	.tool-btn-x {
		border: none;
		background: none;
		color: var(--text-tertiary);
		cursor: pointer;
		padding: 2px;
	}

	@media (max-width: 640px) {
		.tool-label {
			display: none;
		}

		.thread-tab-wrap {
			max-width: 150px;
		}
	}
</style>