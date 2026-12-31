<script lang="ts">
	import { ContainerStatus, UpdatePhase, UpdateState, type InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import type { Client } from '$lib/api/v2/clients/client_pb';
	import { Badge } from '$lib/components/ui/badge';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Card from '$lib/components/ui/card';
	import { companionName } from './companions';
	import LifecycleButtons from './lifecycle-buttons.svelte';
	import PullProgress from './pull-progress.svelte';
	import { statusView } from './status';
	import StatusBadge from './status-badge.svelte';
	import UpdateBadge from './update-badge.svelte';
	import Uptime from './uptime.svelte';

	let {
		client,
		paired,
		onUninstall
	}: {
		client: InstalledClient;
		// The matching entry of the clients stream, if core knows it.
		paired: Client | undefined;
		onUninstall: () => void;
	} = $props();

	const href = $derived('/settings/store/' + encodeURIComponent(client.clientId));
	const cs = $derived(client.state);
	const connected = $derived(paired?.online === true);
	// Companions that are on and in trouble.
	const hints = $derived(
		client.companions.flatMap((ic) => {
			const s = ic.state;
			if (!ic.enabled || !s) return [];
			const down = client.desiredRunning && s.status !== ContainerStatus.RUNNING;
			if (!down && !s.error) return [];
			const what = down ? statusView(s.status, true).label : 'Error';
			return [{ id: ic.companion?.id, text: `${companionName(ic.companion)}: ${what}` }];
		})
	);
</script>

<Card.Root>
	<Card.Header>
		<div class="flex flex-wrap items-center gap-2">
			<Card.Title class="text-base"
				><a {href} class="underline-offset-2 hover:underline">{client.name || client.clientId}</a></Card.Title
			>
			<Badge variant="secondary">{client.kind}</Badge>
			<span class="text-xs text-muted-foreground">{client.version}</span>
			<StatusBadge state={cs} desiredRunning={client.desiredRunning} />
			<UpdateBadge {client} />
			{#if cs?.status === ContainerStatus.RUNNING}
				<Badge variant="outline" class={connected ? 'text-green-700 dark:text-green-400' : 'text-muted-foreground'}>
					{connected ? 'Connected' : 'Not connected'}
				</Badge>
			{/if}
		</div>
	</Card.Header>
	<Card.Content class="grid gap-2">
		{#if cs?.status === ContainerStatus.PULLING}
			<PullProgress pull={cs.pull} />
		{/if}
		{#if client.update?.state === UpdateState.UPDATING && client.update.phase === UpdatePhase.PULLING}
			<PullProgress pull={client.update.pull} />
		{/if}
		<div class="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
			<Uptime state={cs} />
			{#if (cs?.restartCount ?? 0) > 0}<span>Restarted {cs?.restartCount} times</span>{/if}
		</div>
		{#if cs?.error}
			<p class="text-xs text-destructive break-words">{cs.error}</p>
		{/if}
		{#each hints as h (h.id)}
			<p class="text-xs text-destructive" data-testid="companion-hint">{h.text}</p>
		{/each}
	</Card.Content>
	<Card.Footer class="flex-wrap gap-2">
		<LifecycleButtons {client} />
		<Button variant="outline" size="sm" {href}>Settings</Button>
		<Button variant="outline" size="sm" href="{href}#logs">Logs</Button>
		<Button class="cursor-pointer" variant="outline" size="sm" onclick={onUninstall}>Uninstall</Button>
	</Card.Footer>
</Card.Root>
