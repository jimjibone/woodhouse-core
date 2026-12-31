<script lang="ts">
	import { ContainerStatus, type InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import { Badge } from '$lib/components/ui/badge';
	import { companionName, settingTitle } from './companions';
	import PullProgress from './pull-progress.svelte';
	import StatusBadge from './status-badge.svelte';
	import Uptime from './uptime.svelte';

	// The body of the Companions card.
	let { client, schemaJson }: { client: InstalledClient; schemaJson: string | undefined } = $props();
</script>

<ul class="grid gap-4">
	{#each client.companions as ic (ic.companion?.id)}
		{@const c = ic.companion}
		{@const cs = ic.state}
		<li class="grid gap-1" data-testid="companion">
			<div class="flex flex-wrap items-center gap-2">
				<span class="text-sm font-semibold">{companionName(c)}</span>
				<span class="font-mono text-xs text-muted-foreground">{c?.id}</span>
				<Badge variant="secondary">{ic.enabled ? 'On' : 'Off'}</Badge>
				{#if ic.enabled}
					<StatusBadge state={cs} desiredRunning={client.desiredRunning} />
				{/if}
			</div>
			{#if !ic.enabled && c?.enabledWhenKey}
				<p class="text-sm text-muted-foreground">
					Turned on when {settingTitle(schemaJson, c.enabledWhenKey)} is {c.enabledWhenValue}.
				</p>
			{/if}
			{#if cs?.status === ContainerStatus.PULLING}
				<PullProgress pull={cs.pull} />
			{/if}
			<div class="flex flex-wrap gap-x-4 text-xs text-muted-foreground">
				<Uptime state={cs} />
				{#if (cs?.restartCount ?? 0) > 0}<span>Restarted {cs?.restartCount} times</span>{/if}
			</div>
			{#if cs?.error}
				<p class="text-sm text-destructive break-words">{cs.error}</p>
			{/if}
			<p class="font-mono text-xs break-all text-muted-foreground">{c?.image}</p>
		</li>
	{/each}
</ul>
