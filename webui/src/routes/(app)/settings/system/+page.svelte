<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw';
	import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert';
	import * as Alert from '$lib/components/ui/alert';
	import Button from '$lib/components/ui/button/button.svelte';
	import ReportsCard from '$lib/components/wh/system/reports-card.svelte';
	import RebootCard from '$lib/components/wh/system/reboot-card.svelte';
	import StatusCards from '$lib/components/wh/system/status-cards.svelte';
	import UpdatesCard from '$lib/components/wh/system/updates-card.svelte';
	import WindowCard from '$lib/components/wh/system/window-card.svelte';
	import { SystemModel } from '$lib/system/system-model.svelte';

	const model = new SystemModel();

	onMount(() => model.start());
	// Polling stops with the page: it is not left running in the background.
	onDestroy(() => model.stop());
</script>

<main class="grid max-w-2xl gap-4">
	<div class="flex flex-wrap items-center justify-between gap-2">
		<div>
			<h2 class="text-lg font-semibold">System</h2>
			<p class="text-xs text-muted-foreground">Software updates and the state of this device.</p>
		</div>
		{#if model.mode !== 'no-os'}
			<Button
				class="cursor-pointer"
				variant="outline"
				size="sm"
				disabled={model.refreshing}
				onclick={() => model.refresh()}
			>
				<RefreshCwIcon class={model.refreshing ? 'animate-spin' : ''} /> Refresh
			</Button>
		{/if}
	</div>

	{#if model.mode === 'no-os'}
		<Alert.Root data-testid="system-no-os">
			<TriangleAlertIcon />
			<Alert.Title>System management is not available here</Alert.Title>
			<Alert.Description>
				This Woodhouse is not running on a Woodhouse device, so the operating system is not managed from here. Only
				client updates can be scheduled.
			</Alert.Description>
		</Alert.Root>
		<WindowCard {model} />
	{:else}
		<UpdatesCard {model} />
		<WindowCard {model} />
		<StatusCards {model} />
		<ReportsCard {model} />
		<RebootCard {model} />
	{/if}
</main>
