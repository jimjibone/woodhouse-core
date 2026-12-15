<script lang="ts">
	import { Badge } from '$lib/components/ui/badge';
	import * as Card from '$lib/components/ui/card';
	import { Skeleton } from '$lib/components/ui/skeleton';
	import { cn } from '$lib/utils';
	import type { SystemModel } from '$lib/system/system-model.svelte';
	import { formatUptime, joinText, slotBadges, type Tone } from '$lib/system/info';

	// The read-only cards: device, installed software, network and access.
	let { model }: { model: SystemModel } = $props();

	const info = $derived(model.info);
	const wifi = $derived(model.wifi);
	const slots = $derived(info?.slots ?? []);
	const remote = $derived(info?.remoteSupport);
	const lastJoin = $derived(joinText(wifi?.lastJoin));

	const toneClass: Record<Tone, string> = {
		green: 'border-green-600/50 text-green-700 dark:text-green-400',
		blue: 'border-sky-500/60 text-sky-700 dark:text-sky-400',
		red: 'border-destructive/60 text-destructive',
		muted: 'text-muted-foreground'
	};
</script>

{#snippet empty()}
	{#if model.detailError}
		<p class="text-sm text-destructive break-words">Could not read this: {model.detailError}</p>
	{:else}
		<Skeleton class="h-16 w-full" />
	{/if}
{/snippet}

<Card.Root data-testid="device-card">
	<Card.Header><Card.Title class="text-base">Device</Card.Title></Card.Header>
	<Card.Content>
		{#if !info}
			{@render empty()}
		{:else}
			<dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
				<dt class="text-muted-foreground">Name</dt>
				<dd class="break-all">{info.hostname || 'Unknown'}</dd>
				<dt class="text-muted-foreground">Device id</dt>
				<dd class="font-mono break-all">{info.deviceId || 'Unknown'}</dd>
				<dt class="text-muted-foreground">Board</dt>
				<dd>{info.board || 'Unknown'}</dd>
				<dt class="text-muted-foreground">Version</dt>
				<dd>{info.osVersion || 'Unknown'}</dd>
				<dt class="text-muted-foreground">Up for</dt>
				<dd>{formatUptime(info.uptimeSeconds)}</dd>
			</dl>
		{/if}
	</Card.Content>
</Card.Root>

<Card.Root data-testid="slots-card">
	<Card.Header>
		<Card.Title class="text-base">Installed versions</Card.Title>
		<Card.Description>
			The device keeps two copies of its software. An update goes into the copy that is not running and is tried once.
			If the new version fails, the device goes back to the other copy.
		</Card.Description>
	</Card.Header>
	<Card.Content>
		{#if !info}
			{@render empty()}
		{:else if slots.length === 0}
			<p class="text-sm text-muted-foreground">No information about the installed copies.</p>
		{:else}
			<ul class="grid gap-3">
				{#each slots as slot (slot.name)}
					<li class="grid gap-1">
						<div class="flex flex-wrap items-center gap-2">
							<span class="text-sm font-medium">Copy {slot.name}</span>
							{#each slotBadges(slot) as b (b.label)}
								<Badge variant="outline" class={cn(toneClass[b.tone])}>{b.label}</Badge>
							{/each}
						</div>
						<span class="text-xs text-muted-foreground">{slot.version || 'Unknown version'}</span>
					</li>
				{/each}
			</ul>
		{/if}
	</Card.Content>
</Card.Root>

<Card.Root data-testid="network-card">
	<Card.Header><Card.Title class="text-base">Network</Card.Title></Card.Header>
	<Card.Content class="grid gap-3">
		{#if !wifi}
			{@render empty()}
		{:else}
			<dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
				<dt class="text-muted-foreground">WiFi</dt>
				<dd class="break-all">{wifi.connected ? wifi.ssid || 'Connected' : 'Not connected'}</dd>
				<dt class="text-muted-foreground">Ethernet</dt>
				<dd>{wifi.ethernetConnected ? 'Connected' : 'Not connected'}</dd>
				<dt class="text-muted-foreground">Addresses</dt>
				<dd class="font-mono break-all">
					{#if wifi.addresses.length > 0}
						{#each wifi.addresses as a (a)}<div>{a}</div>{/each}
					{:else}
						<span class="font-sans">None</span>
					{/if}
				</dd>
			</dl>
			{#if lastJoin}
				<p class="text-sm text-destructive break-words" data-testid="network-join">{lastJoin}</p>
			{/if}
		{/if}
	</Card.Content>
</Card.Root>

<Card.Root data-testid="access-card">
	<Card.Header>
		<Card.Title class="text-base">Access</Card.Title>
		<Card.Description>Ways in for administrators. These are changed in the Woodhouse app.</Card.Description>
	</Card.Header>
	<Card.Content>
		{#if !info}
			{@render empty()}
		{:else}
			<dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
				<dt class="text-muted-foreground">SSH</dt>
				<dd>{info.sshEnabled ? 'On' : 'Off'}</dd>
				<dt class="text-muted-foreground">Remote support</dt>
				<dd>
					{#if !remote?.enabled}
						Off
					{:else if remote.online}
						On, connected
					{:else}
						On, not connected
					{/if}
				</dd>
				{#if remote?.enabled && remote.online}
					{#if remote.hostname}
						<dt class="text-muted-foreground">Support name</dt>
						<dd class="break-all">{remote.hostname}</dd>
					{/if}
				{/if}
			</dl>
		{/if}
	</Card.Content>
</Card.Root>
