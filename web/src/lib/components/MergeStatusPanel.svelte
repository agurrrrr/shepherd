<script>
	import { t } from '$lib/i18n/index.js';
	import Icon from './Icon.svelte';
	import { conflictFiles, mergeActionsFor } from '$lib/mergeActions.js';

	// Merge status card of one conversation (#22). Opened by clicking the tab's
	// merge badge. Shows what the state means, the conflicting files, and the
	// actions the state offers (decision logic lives in mergeActions.js):
	//   pending  → merge now / discard changes
	//   conflict → let a sheep resolve / merge again / discard changes
	// "Discard changes" is irreversible, so it only runs after an inline
	// confirmation naming the thread and summarizing what is dropped.
	// onAction(kind) resolves to an error string or null; the error is shown
	// here. Success arrives via the thread_updated event, which refreshes the
	// thread props (badge and this panel follow the new state).
	let { thread, onAction = async () => null, onClose = () => {} } = $props();

	let busyAction = $state('');
	let actionError = $state('');
	let confirmingDiscard = $state(false);

	const actions = $derived(mergeActionsFor(thread.merge_state));
	const files = $derived(conflictFiles(thread.merge_detail));

	const actionLabels = {
		resolve: 'threads.merge.actionResolve',
		merge: 'threads.merge.actionMerge',
		discard: 'threads.merge.actionDiscard'
	};

	function stateDesc() {
		if (thread.merge_state === 'pending') return $t('threads.merge.pendingDesc');
		if (thread.merge_state === 'conflict') return $t('threads.merge.conflictDesc');
		return $t('threads.merge.mergedDesc');
	}

	async function run(kind) {
		if (busyAction) return;
		busyAction = kind;
		actionError = '';
		confirmingDiscard = false;
		actionError = (await onAction(kind)) || '';
		busyAction = '';
	}
</script>

<div class="merge-panel card" role="region" aria-label={$t('threads.merge.panelAria')}>
	<div class="merge-head">
		<Icon name={thread.merge_state === 'merged' ? 'check-circle' : 'alert-triangle'} size={15} class="merge-icon {thread.merge_state}" />
		<strong class="merge-title">{$t(`threads.merge.${thread.merge_state}`)}</strong>
		<span class="merge-thread" title={thread.title}>#{thread.id} {thread.title}</span>
		<span class="merge-head-spacer"></span>
		<button class="btn btn-sm btn-ghost" onclick={onClose} aria-label={$t('common.close')}>
			<Icon name="x" size={12} stroke={2.2} />
		</button>
	</div>

	<p class="merge-desc">{stateDesc()}</p>

	{#if files.length > 0}
		<p class="merge-files-label">{$t('threads.merge.filesLabel', { count: files.length })}</p>
		<ul class="merge-files mono">
			{#each files as f}
				<li>{f}</li>
			{/each}
		</ul>
	{/if}

	{#if actionError}
		<div class="merge-error" role="alert">
			<Icon name="alert-triangle" size={13} />
			<span>{actionError}</span>
		</div>
	{/if}

	{#if actions.length > 0}
		{#if confirmingDiscard}
			<div class="discard-confirm" role="alertdialog" aria-label={$t('threads.merge.discardConfirmAria')}>
				<p class="discard-confirm-title">{$t('threads.merge.discardConfirmTitle')}</p>
				<p class="discard-confirm-body">
					{$t('threads.merge.discardConfirmBody', { title: thread.title || `#${thread.id}` })}
				</p>
				{#if files.length > 0}
					<p class="discard-confirm-files mono">{$t('threads.merge.discardConfirmFiles', { count: files.length })}</p>
				{/if}
				<p class="discard-confirm-note">{$t('threads.merge.discardIrreversible')}</p>
				<div class="discard-confirm-actions">
					<button class="btn btn-sm btn-danger" onclick={() => run('discard')} disabled={!!busyAction}>
						{$t('threads.merge.actionDiscard')}
					</button>
					<button class="btn btn-sm btn-ghost" onclick={() => { confirmingDiscard = false; }} disabled={!!busyAction}>
						{$t('common.cancel')}
					</button>
				</div>
			</div>
		{:else}
			<div class="merge-actions">
				{#each actions as kind}
					<button
						class="btn btn-sm"
						class:btn-primary={kind === 'resolve'}
						class:btn-danger={kind === 'discard'}
						onclick={() => { if (kind === 'discard') confirmingDiscard = true; else run(kind); }}
						disabled={!!busyAction}
					>
						{$t(actionLabels[kind])}
					</button>
				{/each}
			</div>
		{/if}
	{/if}
</div>

<style>
	.merge-panel {
		flex-shrink: 0;
		margin-bottom: 10px;
		padding: 10px 12px;
	}

	.merge-head {
		display: flex;
		align-items: center;
		gap: 8px;
		min-width: 0;
	}

	.merge-head :global(.merge-icon.pending) { color: var(--warning); }
	.merge-head :global(.merge-icon.conflict) { color: var(--danger-text); }
	.merge-head :global(.merge-icon.merged) { color: var(--success); }

	.merge-title {
		font-size: var(--fs-xs);
		white-space: nowrap;
	}

	.merge-thread {
		font-size: var(--fs-xs);
		color: var(--text-tertiary);
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
		min-width: 0;
	}

	.merge-head-spacer { flex: 1; }

	.merge-desc {
		font-size: var(--fs-xs);
		color: var(--text-secondary);
		margin: 8px 0 0;
	}

	.merge-files-label {
		font-size: var(--fs-xs);
		color: var(--text-tertiary);
		margin: 8px 0 4px;
	}

	.merge-files {
		margin: 0;
		padding: 6px 10px;
		list-style: none;
		font-size: var(--fs-xs);
		color: var(--danger-text);
		background: var(--bg-input);
		box-shadow: var(--px-bevel-in);
		max-height: 140px;
		overflow-y: auto;
	}

	.merge-files li {
		overflow-wrap: anywhere;
	}

	.merge-error {
		display: flex;
		align-items: center;
		gap: 8px;
		margin-top: 8px;
		padding: 6px 10px;
		font-size: var(--fs-xs);
		color: var(--danger-text);
		background: var(--bg-2);
		box-shadow: var(--px-ring);
	}

	.merge-error span {
		flex: 1;
		min-width: 0;
		overflow-wrap: anywhere;
	}

	.merge-actions {
		display: flex;
		flex-wrap: wrap;
		gap: 6px;
		margin-top: 10px;
	}

	.discard-confirm {
		margin-top: 10px;
		padding: 10px;
		background: var(--card-2);
		box-shadow: var(--px-ring);
	}

	.discard-confirm-title {
		font-size: var(--fs-xs);
		color: var(--danger-text);
		margin: 0 0 6px;
	}

	.discard-confirm-body,
	.discard-confirm-files,
	.discard-confirm-note {
		font-size: var(--fs-xs);
		color: var(--text-secondary);
		margin: 0 0 6px;
		overflow-wrap: anywhere;
	}

	.discard-confirm-note {
		color: var(--warning);
	}

	.discard-confirm-actions {
		display: flex;
		gap: 6px;
		margin-top: 8px;
	}
</style>