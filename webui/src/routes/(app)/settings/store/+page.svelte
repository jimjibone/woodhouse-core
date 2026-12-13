<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw';
	import type { Client } from '$lib/api/v2/clients/client_pb';
	import type { CatalogueClient, InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Tabs from '$lib/components/ui/tabs';
	import AvailableCard from '$lib/components/wh/store/available-card.svelte';
	import InstalledCard from '$lib/components/wh/store/installed-card.svelte';
	import InstallDialog from '$lib/components/wh/store/install-dialog.svelte';
	import StoreStatus from '$lib/components/wh/store/store-status.svelte';
	import UninstallDialog from '$lib/components/wh/store/uninstall-dialog.svelte';
	import { formatTime } from '$lib/components/wh/store/format';
	import { ClientsStore } from '$lib/stores/clients-stream';
	import { InstalledStore } from '$lib/stores/installed-stream';
	import { StoreInfo } from '$lib/stores/store-info.svelte';
	import { useConnectionContext } from '$lib/stores/connection-status.svelte';
	import { Skeleton } from '$lib/components/ui/skeleton';

	const info = new StoreInfo();
	const connStatus = useConnectionContext();

	let installed = $state<InstalledClient[]>([]);
	let loaded = $state(false);
	let streamDisabled = $state(false);
	let streamError = $state('');
	let connected = $state(false);
	let backoff = $state(0);
	let clients = $state<Client[]>([]);

	onDestroy(
		InstalledStore.subscribe((u) => {
			installed = u.installed;
			loaded = u.loaded;
			streamDisabled = u.disabled;
			// The stream can learn this before the unary calls return.
			if (u.disabled) info.disabled = true;
			streamError = u.error;
			connected = u.connected;
			backoff = u.backoff;
			connStatus.set(u.connected, !u.connected && u.backoff > 0);
		})
	);
	onDestroy(ClientsStore.subscribe((u) => (clients = u.clients)));
	onDestroy(() => connStatus.reset());
	onMount(() => info.load());

	const disabled = $derived(info.disabled || streamDisabled);

	// Installed is the default view when anything is installed; the user's
	// own choice sticks.
	let chosen = $state<string | undefined>(undefined);
	const tab = $derived(chosen ?? (installed.length > 0 ? 'installed' : 'available'));

	const pairedFor = (c: InstalledClient) => {
		const id = c.woodhouseClientId || c.clientId;
		return clients.find((x) => x.id === id);
	};

	let installing = $state<CatalogueClient | undefined>(undefined);
	let uninstalling = $state<InstalledClient | undefined>(undefined);

	// The stream, not the catalogue fetch, says what is installed now.
	const installedVersion = (id: string) => installed.find((i) => i.clientId === id)?.version ?? '';
</script>

<main class="grid gap-4">
	<div class="flex flex-wrap items-center justify-between gap-2">
		<div>
			<h2 class="text-lg font-semibold">Client store</h2>
			{#if info.catalogue && info.hasCatalogue}
				<p class="text-xs text-muted-foreground">
					Catalogue {info.catalogue.channel}, serial {info.catalogue.serial}, fetched {formatTime(
						info.catalogue.fetchedAtMs
					)}
				</p>
			{/if}
		</div>
		<Button class="cursor-pointer" variant="outline" size="sm" disabled={info.loading} onclick={() => info.load(true)}>
			<RefreshCwIcon class={info.loading ? 'animate-spin' : ''} /> Refresh
		</Button>
	</div>

	<StoreStatus {info} />
	{#if !disabled && streamError}
		<p class="text-sm text-destructive">{streamError}</p>
	{/if}

	{#if !disabled}
		<Tabs.Root value={tab} onValueChange={(v) => (chosen = v)}>
			<Tabs.List>
				<Tabs.Trigger value="installed">Installed ({installed.length})</Tabs.Trigger>
				<Tabs.Trigger value="available">Available</Tabs.Trigger>
			</Tabs.List>

			<Tabs.Content value="installed" class="grid gap-3 pt-2">
				{#if !loaded}
					<Skeleton class="h-24 w-full" />
				{:else if installed.length === 0}
					<p class="text-sm text-muted-foreground">
						Nothing is installed.
						<button class="cursor-pointer underline underline-offset-2" onclick={() => (chosen = 'available')}>
							Browse the available clients.
						</button>
					</p>
				{:else}
					{#each installed as c (c.clientId)}
						<InstalledCard client={c} paired={pairedFor(c)} onUninstall={() => (uninstalling = c)} />
					{/each}
				{/if}
			</Tabs.Content>

			<Tabs.Content value="available" class="grid gap-3 pt-2">
				{#if !info.loaded}
					<Skeleton class="h-24 w-full" />
				{:else if (info.catalogue?.clients ?? []).length === 0}
					<p class="text-sm text-muted-foreground">The catalogue lists no clients.</p>
				{:else}
					{#each info.catalogue?.clients ?? [] as entry (entry.id)}
						<AvailableCard
							{entry}
							installedVersion={installedVersion(entry.id)}
							blockedReason={info.installBlockedReason}
							onInstall={() => (installing = entry)}
						/>
					{/each}
				{/if}
			</Tabs.Content>
		</Tabs.Root>
	{/if}
</main>

{#if installing}
	<InstallDialog entry={installing} onClose={() => (installing = undefined)} />
{/if}
{#if uninstalling}
	<UninstallDialog client={uninstalling} onClose={() => (uninstalling = undefined)} onUninstalled={() => info.load()} />
{/if}
