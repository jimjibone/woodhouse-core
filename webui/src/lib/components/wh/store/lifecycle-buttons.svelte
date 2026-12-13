<script lang="ts">
	import PlayIcon from '@lucide/svelte/icons/play';
	import RotateCwIcon from '@lucide/svelte/icons/rotate-cw';
	import SquareIcon from '@lucide/svelte/icons/square';
	import { ContainerStatus, type InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import Button from '$lib/components/ui/button/button.svelte';
	import { runLifecycle, type LifecycleAction } from './actions';

	let { client }: { client: InstalledClient } = $props();

	let busy = $state(false);
	const label = $derived(client.name || client.clientId);
	const pulling = $derived(client.state?.status === ContainerStatus.PULLING);

	const run = async (action: LifecycleAction) => {
		busy = true;
		try {
			await runLifecycle(action, client.clientId, label);
		} finally {
			busy = false;
		}
	};
</script>

{#if client.desiredRunning}
	<Button class="cursor-pointer" variant="outline" size="sm" disabled={busy} onclick={() => run('stop')}>
		<SquareIcon /> Stop
	</Button>
{:else}
	<Button class="cursor-pointer" variant="outline" size="sm" disabled={busy || pulling} onclick={() => run('start')}>
		<PlayIcon /> Start
	</Button>
{/if}
<Button
	class="cursor-pointer"
	variant="outline"
	size="sm"
	disabled={busy || pulling || !client.desiredRunning}
	onclick={() => run('restart')}
>
	<RotateCwIcon /> Restart
</Button>
