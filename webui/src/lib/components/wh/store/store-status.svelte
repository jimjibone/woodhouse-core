<script lang="ts">
	import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert';
	import CircleAlertIcon from '@lucide/svelte/icons/circle-alert';
	import InfoIcon from '@lucide/svelte/icons/info';
	import * as Alert from '$lib/components/ui/alert';
	import type { StoreInfo } from '$lib/stores/store-info.svelte';
	import { formatTime } from './format';

	// The banners that say why the store cannot be used, or not fully: off, no
	// engine, engine warnings and catalogue problems.
	let { info, showCatalogue = true }: { info: StoreInfo; showCatalogue?: boolean } = $props();

	const cat = $derived(info.catalogue);
</script>

{#if info.disabled}
	<Alert.Root>
		<InfoIcon />
		<Alert.Title>Client store is off</Alert.Title>
		<Alert.Description>
			<p>
				Core is not running the client installer. Either it is turned off, or it failed to start; core's log says which.
			</p>
			<p>
				To turn it on, set <code class="font-mono text-xs">installer.enabled: true</code> in core's config file and restart
				core.
			</p>
		</Alert.Description>
	</Alert.Root>
{:else}
	{#if info.engineError}
		<Alert.Root variant="destructive">
			<CircleAlertIcon />
			<Alert.Title>Could not check the container engine</Alert.Title>
			<Alert.Description>{info.engineError}</Alert.Description>
		</Alert.Root>
	{:else if info.engine && !info.engine.available}
		<Alert.Root variant="destructive">
			<CircleAlertIcon />
			<Alert.Title>No container engine</Alert.Title>
			<Alert.Description>
				<p>{info.engine.error || 'Core found no container engine.'}</p>
				<p>
					Install rootless Podman (recommended) or Docker on the host running core, make sure its socket is reachable by
					core, then press Refresh. Clients cannot be installed until then.
				</p>
			</Alert.Description>
		</Alert.Root>
	{/if}

	{#if info.engine?.available && info.engine.warnings.length > 0}
		<Alert.Root variant="warning">
			<TriangleAlertIcon />
			<Alert.Title>Container engine warning</Alert.Title>
			<Alert.Description>
				{#each info.engine.warnings as w, i (i)}
					<p>{w}</p>
				{/each}
			</Alert.Description>
		</Alert.Root>
	{/if}

	{#if showCatalogue}
		{#if info.catalogueError}
			<Alert.Root variant="destructive">
				<CircleAlertIcon />
				<Alert.Title>Could not load the catalogue</Alert.Title>
				<Alert.Description>{info.catalogueError}</Alert.Description>
			</Alert.Root>
		{:else if cat}
			{#if cat.lastError && info.hasCatalogue}
				<Alert.Root variant="warning">
					<TriangleAlertIcon />
					<Alert.Title>Catalogue could not be updated</Alert.Title>
					<Alert.Description>
						<p>{cat.lastError}</p>
						<p>Showing the copy fetched {formatTime(cat.fetchedAtMs)}.</p>
					</Alert.Description>
				</Alert.Root>
			{:else if !info.hasCatalogue}
				<Alert.Root variant="destructive">
					<CircleAlertIcon />
					<Alert.Title>No catalogue available</Alert.Title>
					<Alert.Description>
						<p>{cat.lastError || 'Core has not fetched the catalogue yet.'}</p>
						<p>Clients cannot be installed until a catalogue has been fetched. Press Refresh to try again.</p>
					</Alert.Description>
				</Alert.Root>
			{/if}
			{#if info.expired}
				<Alert.Root variant="destructive">
					<CircleAlertIcon />
					<Alert.Title>Catalogue has expired</Alert.Title>
					<Alert.Description>
						It expired {formatTime(cat.expiresMs)}. Clients cannot be installed from it. Press Refresh to fetch a
						current one.
					</Alert.Description>
				</Alert.Root>
			{/if}
		{/if}
	{/if}
{/if}
