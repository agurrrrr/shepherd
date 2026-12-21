<script>
	import { onMount } from 'svelte';
	import { apiGet } from '$lib/api.js';
	import { t } from '$lib/i18n/index.js';
	import PageHeader from '$lib/components/PageHeader.svelte';
	import SheepManager from '$lib/components/SheepManager.svelte';

	// The /sheep route renders the shared SheepManager component (#11) — the
	// Settings sheep tab shows the same component, so neither screen keeps its
	// own copy of the list, add form, or mutations.
	let sheepCount = $state(null);

	onMount(async () => {
		const res = await apiGet('/api/sheep');
		if (res?.data) sheepCount = res.data.length;
	});
</script>

<div class="page">
	<PageHeader
		eyebrow="Watch · Flock"
		title="Sheep"
		count={sheepCount}
		subtitle={$t('sheep.pageSubtitle')}
	/>

	<SheepManager />
</div>

<style>
	.page { max-width: var(--content-max); }
</style>