<script lang="ts">
	import type { Companion, InstalledCompanion } from '$lib/api/v2/clients/install_service_pb';
	import { companionDeviceList, companionName } from './companions';
	import DevicePaths from './device-paths.svelte';

	// Device inputs grouped per companion. paths is keyed by companion id; an
	// entry is made, from prefill, the first time a companion is shown and is
	// kept after it is hidden.
	let {
		companions,
		prefill = [],
		paths = $bindable(),
		showErrors = false
	}: {
		companions: Companion[];
		prefill?: InstalledCompanion[];
		paths: Record<string, string[]>;
		showErrors?: boolean;
	} = $props();

	const shown = $derived(companions.filter((c) => companionDeviceList(c).length > 0));

	$effect.pre(() => {
		for (const c of shown) {
			if (!paths[c.id]) paths[c.id] = [...(prefill.find((p) => p.companion?.id === c.id)?.devicePaths ?? [])];
		}
	});
</script>

{#each shown as c (c.id)}
	{#if paths[c.id]}
		<div class="grid gap-2" data-testid="companion-devices">
			<h4 class="text-sm font-medium">{companionName(c)}</h4>
			<DevicePaths devices={companionDeviceList(c)} bind:paths={paths[c.id]} {showErrors} />
		</div>
	{/if}
{/each}
