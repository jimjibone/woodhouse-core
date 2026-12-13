<script lang="ts">
	import type { CatalogueClient } from '$lib/api/v2/clients/install_service_pb';
	import { Badge } from '$lib/components/ui/badge';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Card from '$lib/components/ui/card';
	import * as Collapsible from '$lib/components/ui/collapsible';
	import { cn } from '$lib/utils';
	import { formatTime } from './format';
	import { newestCompatible } from './versions';

	let {
		entry,
		installedVersion,
		blockedReason = '',
		onInstall
	}: {
		entry: CatalogueClient;
		// What is installed now, from the installed stream; empty if nothing.
		installedVersion: string;
		// Why installs are blocked right now; empty when they are allowed.
		blockedReason?: string;
		onInstall: () => void;
	} = $props();

	const newest = $derived(newestCompatible(entry.versions));
	const installed = $derived(installedVersion !== '');
	const reason = $derived(blockedReason || (newest ? '' : 'No version of this client works with this core.'));
</script>

<Card.Root>
	<Card.Header>
		<div class="flex flex-wrap items-center gap-2">
			<Card.Title class="text-base">{entry.name || entry.id}</Card.Title>
			<Badge variant="secondary">{entry.kind}</Badge>
			<Badge variant="outline">{entry.publisher}</Badge>
			{#if installed}
				<Badge href="/settings/store/{encodeURIComponent(entry.id)}">Installed {installedVersion}</Badge>
			{/if}
		</div>
		<Card.Description>{entry.description}</Card.Description>
	</Card.Header>
	<Card.Content class="grid gap-2">
		<div class="text-xs text-muted-foreground">
			{#if newest}Newest compatible version: {newest.version}{:else}No compatible version{/if}
		</div>
		{#if entry.versions.length > 1 || entry.versions.some((v) => !v.compatible || v.revoked)}
			<Collapsible.Root>
				<Collapsible.Trigger class="cursor-pointer text-xs text-muted-foreground underline underline-offset-2">
					All versions ({entry.versions.length})
				</Collapsible.Trigger>
				<Collapsible.Content>
					<ul class="mt-2 grid gap-1 text-xs">
						{#each entry.versions as v (v.version)}
							{@const usable = v.compatible && !v.revoked}
							<li class={cn('flex flex-wrap gap-x-2', !usable && 'text-muted-foreground opacity-60')}>
								<span class="font-mono">{v.version}</span>
								<span>{formatTime(v.publishedMs)}</span>
								{#if v.revoked}<span>revoked</span>{/if}
								{#if !v.compatible}<span>{v.incompatibleReason || 'not compatible with this core'}</span>{/if}
							</li>
						{/each}
					</ul>
				</Collapsible.Content>
			</Collapsible.Root>
		{/if}
	</Card.Content>
	<Card.Footer class="flex-wrap gap-3">
		{#if installed}
			<Button variant="outline" href="/settings/store/{encodeURIComponent(entry.id)}">Manage</Button>
		{:else}
			<Button class="cursor-pointer" disabled={reason !== ''} onclick={onInstall}>Install</Button>
			{#if reason}<span class="text-xs text-muted-foreground">{reason}</span>{/if}
		{/if}
	</Card.Footer>
</Card.Root>
