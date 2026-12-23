<script>
	import { tick } from 'svelte';
	import { t } from '$lib/i18n/index.js';
	import { formatDateTime } from '$lib/shepherdFormat.js';
	import Icon from './Icon.svelte';

	// Conversation tab row inside the project screen's Live Output tab (#21).
	// One tab per thread the parent passes — the default conversation, the
	// working ones and the ones opened on this screen (#50): title (issue
	// threads carry the issue number), running/waiting/idle status, a closed
	// mark, unread-output badge, merge-state badge.
	// "New conversation" opens a thread via POST and the parent switches to it.
	// Rename, close and reopen act on the active tab through PATCH; when the
	// server refuses (running/pending tasks, default/shepherd thread, or an
	// issue thread whose issue still exists) the reason is shown under the
	// row. Closing a closed thread only removes its tab. Every other
	// conversation is in the conversation list: a searchable menu read one
	// page at a time, whose rows open as tabs.
	//
	// threads: the tabs (thread JSON + `unread` from the buffer store).
	// activeId: active thread id.
	// onOpen(id) shows a conversation picked from the list as a tab.
	// loadPage({ q, page }) resolves to { items, total, totalPages }: one page
	// of the project's conversations, most recently active first.
	// onRename/onClose/onReopen resolve to an error string or null; the row
	// shows a non-null result itself.
	// onMergeBadge opens the merge status card for a thread (#22); the parent
	// also selects that thread so the card describes what was clicked.
	let {
		threads = [],
		activeId = null,
		onChange = () => {},
		onOpen = () => {},
		loadPage = async () => ({ items: [], total: 0, totalPages: 1 }),
		onCreate = () => {},
		onRename = async () => null,
		onClose = async () => null,
		onReopen = async () => null,
		onMergeBadge = () => {}
	} = $props();

	let editingId = $state(null);
	let editTitle = $state('');
	let editEl = $state(null);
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

	async function reopenActive() {
		if (!activeThread || busy) return;
		busy = true;
		actionError = (await onReopen(activeThread.id)) || '';
		busy = false;
	}

	let showList = $state(false);
	let listQuery = $state('');
	let listItems = $state([]);
	let listTotal = $state(0);
	let listPage = $state(1);
	let listTotalPages = $state(1);
	let listLoading = $state(false);
	let listSeq = 0;
	let searchTimer = null;

	async function loadList(page) {
		const seq = ++listSeq;
		listLoading = true;
		const res = await loadPage({ q: listQuery.trim(), page });
		if (seq !== listSeq) return;
		listItems = page === 1 ? res.items : [...listItems, ...res.items];
		listTotal = res.total;
		listPage = page;
		listTotalPages = res.totalPages;
		listLoading = false;
	}

	function toggleList() {
		showList = !showList;
		if (showList) loadList(1);
	}

	function onListSearch() {
		clearTimeout(searchTimer);
		searchTimer = setTimeout(() => loadList(1), 250);
	}

	function openFromList(id) {
		showList = false;
		onOpen(id);
	}
</script>

<div class="thread-tabs-bar">
	<!-- Roving tabindex lives on the tab buttons (APG tabs pattern), so the
	     tablist container is deliberately not a focus stop of its own. -->
	<!-- svelte-ignore a11y_interactive_supports_focus -->
	<div class="thread-tabs" role="tablist" aria-label={$t('threads.tabsAria')} bind:this={tabsEl} onkeydown={onKeydown}>
		{#each threads as th (th.id)}
			<div class="thread-tab-wrap" class:active={th.id === activeId} class:closed={th.status === 'closed'}>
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
					{#if th.status === 'closed'}
						<span class="tt-closed-mark">{$t('threads.status.closed')}</span>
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
	</div>

	<div class="thread-tab-tools">
		{#if activeThread && editingId == null}
			{@const closeLabel = $t(activeThread.status === 'closed' ? 'threads.closeTab' : 'threads.close')}
			{#if activeThread.status === 'closed'}
				<button class="btn btn-xs" onclick={reopenActive} disabled={busy}>
					<Icon name="refresh-cw" size={11} />
					{$t('threads.reopen')}
				</button>
			{:else}
				<button class="btn btn-xs tool-btn" onclick={startRename} disabled={busy} title={$t('threads.rename')} aria-label={$t('threads.rename')}>
					<Icon name="edit" size={12} />
				</button>
			{/if}
			<button class="btn btn-xs tool-btn" onclick={closeActive} disabled={busy} title={closeLabel} aria-label={closeLabel}>
				<Icon name="x" size={12} stroke={2.2} />
			</button>
		{/if}
		<button class="btn btn-xs btn-primary" onclick={create} disabled={busy} title={$t('threads.newConversation')} aria-label={$t('threads.newConversation')}>
			<Icon name="plus" size={12} stroke={2.2} />
			<span class="tool-label">{$t('threads.newConversation')}</span>
		</button>
		<button class="btn btn-xs tool-btn" onclick={toggleList} aria-expanded={showList} aria-controls="thread-list-menu" title={$t('threads.listMenu')} aria-label={$t('threads.listMenu')}>
			<Icon name="menu" size={12} />
		</button>
		{#if showList}
			<div class="tt-list-menu card" id="thread-list-menu">
				<input
					class="input tt-list-search"
					type="search"
					placeholder={$t('threads.listSearch')}
					aria-label={$t('threads.listSearch')}
					bind:value={listQuery}
					oninput={onListSearch}
				/>
				<div class="tt-list-rows">
					{#each listItems as th (th.id)}
						<button type="button" class="tt-list-row" onclick={() => openFromList(th.id)} title={threadLabel(th)}>
							<span class="tt-dot" class:running={!!th.running_task_id} class:pending={!th.running_task_id && th.pending_count > 0} aria-label={$t(statusKey(th))}></span>
							<span class="tt-title">{threadLabel(th)}</span>
							{#if th.kind === 'issue' && th.issue_id}
								<span class="tt-issue mono num">#{th.issue_id}</span>
							{/if}
							{#if th.status === 'closed'}
								<span class="tt-closed-mark">{$t('threads.status.closed')}</span>
							{/if}
							<span class="tt-list-time mono num">{formatDateTime(th.last_activity).slice(0, 16)}</span>
						</button>
					{/each}
					{#if !listLoading && listItems.length === 0}
						<p class="tt-list-note text-muted">{$t('threads.listEmpty')}</p>
					{/if}
				</div>
				<div class="tt-list-foot">
					<span class="text-muted mono num">{listItems.length} / {listTotal}</span>
					{#if listPage < listTotalPages}
						<button class="btn btn-xs" onclick={() => loadList(listPage + 1)} disabled={listLoading}>{$t('threads.listMore')}</button>
					{/if}
				</div>
			</div>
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

	.tt-closed-mark {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
		flex-shrink: 0;
	}

	.thread-tab-wrap.closed .tt-title {
		color: var(--text-tertiary);
	}

	.tt-list-menu {
		position: absolute;
		right: 0;
		top: 100%;
		z-index: 30;
		margin-top: 4px;
		padding: 8px;
		width: min(420px, 100%);
		display: flex;
		flex-direction: column;
		gap: 6px;
		background: var(--bg-2);
		box-shadow: var(--px-ring), var(--px-bevel), var(--shadow-2);
	}

	.tt-list-search {
		height: 28px;
		font-size: var(--fs-xs);
		padding: 2px 8px;
	}

	.tt-list-rows {
		display: flex;
		flex-direction: column;
		max-height: min(360px, 50vh);
		overflow-y: auto;
	}

	.tt-list-row {
		display: flex;
		align-items: center;
		gap: 6px;
		padding: 5px 6px;
		border: none;
		background: none;
		color: var(--text-secondary);
		font-size: var(--fs-xs);
		text-align: left;
		white-space: nowrap;
		min-width: 0;
		cursor: pointer;
		border-radius: 0;
	}

	.tt-list-row:hover,
	.tt-list-row:focus-visible {
		background: var(--bg-1);
		color: var(--text-primary);
	}

	.tt-list-row .tt-title {
		flex: 1;
		min-width: 0;
	}

	.tt-list-time {
		font-size: var(--fs-2xs);
		color: var(--text-tertiary);
		flex-shrink: 0;
	}

	.tt-list-note {
		font-size: var(--fs-xs);
		padding: 6px;
		margin: 0;
	}

	.tt-list-foot {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 8px;
		font-size: var(--fs-2xs);
		min-height: 24px;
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