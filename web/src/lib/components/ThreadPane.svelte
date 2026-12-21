<script>
	import MagiStreamPanel from './MagiStreamPanel.svelte';
	import SubagentStreamPanel from './SubagentStreamPanel.svelte';
	import OutputViewer from './OutputViewer.svelte';

	// One conversation's output pane (#21). The project screen routes lines to
	// the same three components the old single-buffer view used: MAGI provider
	// → MagiStreamPanel, any [SUB:… demux line → SubagentStreamPanel, otherwise
	// OutputViewer. The routing decision moved here from +page.svelte.
	let { lines = [], magi = false } = $props();

	let hasSubagentOutput = $derived(lines.some((line) => /^\[SUB:/.test(line ?? '')));
</script>

{#if magi}
	<MagiStreamPanel lines={lines} maxHeight="none" />
{:else if hasSubagentOutput}
	<SubagentStreamPanel lines={lines} maxHeight="none" />
{:else}
	<OutputViewer lines={lines} maxHeight="none" />
{/if}