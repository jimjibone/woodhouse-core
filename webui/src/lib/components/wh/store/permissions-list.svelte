<script lang="ts">
	import type { ClientPermissions } from '$lib/api/v2/clients/install_service_pb';

	let {
		permissions,
		// The list is for a companion container, which has no way to core.
		companion = false
	}: { permissions: ClientPermissions | undefined; companion?: boolean } = $props();

	const network = $derived.by(() => {
		switch (permissions?.network) {
			case 'outbound':
				if (companion) {
					return 'Reaches its client on a private network, and can also make outgoing network connections (to the internet and your local network). Incoming connections are not allowed.';
				}
				return 'Can make outgoing network connections (to the internet and your local network). Incoming connections are not allowed.';
			case 'host':
				return 'Shares the host network. It can see and use every network interface of the host, listen on any port and receive broadcasts.';
			case 'none':
			case '':
			case undefined:
				if (companion) return 'Only reaches its client, on a private network.';
				return 'No network access, apart from its private connection to core.';
		}
		return `Network access: ${permissions?.network}`;
	});
	const wide = $derived(permissions?.network === 'host');
</script>

<ul class="grid gap-2 text-sm">
	<li class="flex gap-2">
		<span class="font-medium">Network</span>
		<span class={wide ? 'text-amber-700 dark:text-amber-400' : 'text-muted-foreground'}>{network}</span>
	</li>
	{#each permissions?.ports ?? [] as port, i (i)}
		<li class="flex gap-2" data-testid="port-permission">
			<span class="font-medium">Port</span>
			<span class="text-muted-foreground">
				Opens {port.protocol.toUpperCase()}
				{port.port} on the local network: {port.description}
			</span>
		</li>
	{/each}
	{#each permissions?.devices ?? [] as dev, i (i)}
		<li class="flex gap-2">
			<span class="font-medium">Device ({dev.kind})</span>
			<span class="text-muted-foreground">{dev.description}</span>
		</li>
	{/each}
	{#if (permissions?.devices ?? []).length === 0}
		<li class="text-muted-foreground">No access to host devices.</li>
	{/if}
</ul>
