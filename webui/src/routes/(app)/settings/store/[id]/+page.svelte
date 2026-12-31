<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { page } from '$app/state';
	import { goto } from '$app/navigation';
	import ArrowLeftIcon from '@lucide/svelte/icons/arrow-left';
	import { ContainerStatus, UpdateState, type InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import type { Client } from '$lib/api/v2/clients/client_pb';
	import { Badge } from '$lib/components/ui/badge';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Card from '$lib/components/ui/card';
	import { NativeSelect } from '$lib/components/ui/native-select';
	import { Skeleton } from '$lib/components/ui/skeleton';
	import CompanionList from '$lib/components/wh/store/companion-list.svelte';
	import CompanionPermissions from '$lib/components/wh/store/companion-permissions.svelte';
	import { companionName } from '$lib/components/wh/store/companions';
	import { formatTime } from '$lib/components/wh/store/format';
	import FirewallSection from '$lib/components/wh/store/firewall-section.svelte';
	import LifecycleButtons from '$lib/components/wh/store/lifecycle-buttons.svelte';
	import LogsView from '$lib/components/wh/store/logs-view.svelte';
	import PermissionsList from '$lib/components/wh/store/permissions-list.svelte';
	import PullProgress from '$lib/components/wh/store/pull-progress.svelte';
	import SettingsSection from '$lib/components/wh/store/settings-section.svelte';
	import StatusBadge from '$lib/components/wh/store/status-badge.svelte';
	import UpdateBadge from '$lib/components/wh/store/update-badge.svelte';
	import UpdateSection from '$lib/components/wh/store/update-section.svelte';
	import StoreStatus from '$lib/components/wh/store/store-status.svelte';
	import UninstallDialog from '$lib/components/wh/store/uninstall-dialog.svelte';
	import Uptime from '$lib/components/wh/store/uptime.svelte';
	import { userData } from '$lib/stores/auth-store';
	import { ClientsStore } from '$lib/stores/clients-stream';
	import { useConnectionContext } from '$lib/stores/connection-status.svelte';
	import { InstalledStore } from '$lib/stores/installed-stream';
	import { StoreInfo } from '$lib/stores/store-info.svelte';

	const id = $derived(page.params.id ?? '');
	const info = new StoreInfo();
	const connStatus = useConnectionContext();

	let installed = $state<InstalledClient[]>([]);
	let loaded = $state(false);
	let clients = $state<Client[]>([]);

	onDestroy(
		InstalledStore.subscribe((u) => {
			installed = u.installed;
			loaded = u.loaded;
			if (u.disabled) info.disabled = true;
			connStatus.set(u.connected, !u.connected && u.backoff > 0);
		})
	);
	onDestroy(ClientsStore.subscribe((u) => (clients = u.clients)));
	onDestroy(() => connStatus.reset());
	onMount(() => info.load());

	const client = $derived(installed.find((c) => c.clientId === id));
	const paired = $derived(
		client ? clients.find((c) => c.id === (client.woodhouseClientId || client.clientId)) : undefined
	);
	const cs = $derived(client?.state);

	const companions = $derived((client?.companions ?? []).flatMap((ic) => (ic.companion ? [ic.companion] : [])));
	const enabledCompanions = $derived((client?.companions ?? []).filter((ic) => ic.enabled));
	// Whose logs are shown: '' is the client. A companion that is turned off
	// falls back to the client.
	let chosenLogs = $state('');
	const logsId = $derived(enabledCompanions.some((ic) => ic.companion?.id === chosenLogs) ? chosenLogs : '');
	const logsState = $derived(
		logsId ? enabledCompanions.find((ic) => ic.companion?.id === logsId)?.state : client?.state
	);

	// The schema of the installed version. undefined (unknown) edits the
	// config as JSON instead.
	const schemaJson = $derived.by(() => {
		if (!client) return undefined;
		const entry = info.catalogue?.clients.find((c) => c.id === client.clientId);
		return entry?.versions.find((v) => v.version === client.version)?.configSchemaJson;
	});
	const schemaReady = $derived(info.loaded);

	let uninstalling = $state(false);

	// A link such as #logs only has a target once the client has loaded.
	let scrolledToHash = false;
	$effect(() => {
		if (client && !scrolledToHash) {
			scrolledToHash = true;
			const hash = location.hash.slice(1);
			if (hash) setTimeout(() => document.getElementById(hash)?.scrollIntoView(), 0);
		}
	});
</script>

<main class="grid gap-4">
	<div>
		<Button variant="ghost" size="sm" href="/settings/store" class="-ml-3"><ArrowLeftIcon /> Client store</Button>
	</div>

	<StoreStatus {info} showCatalogue={false} />

	{#if info.disabled}
		<!-- StoreStatus says why. -->
	{:else if !loaded}
		<Skeleton class="h-32 w-full" />
	{:else if !client}
		<Card.Root>
			<Card.Header>
				<Card.Title>Not installed</Card.Title>
				<Card.Description>
					No client with the id <span class="font-mono">{id}</span> is installed.
				</Card.Description>
			</Card.Header>
			<Card.Footer>
				<Button variant="outline" href="/settings/store">Back to the store</Button>
			</Card.Footer>
		</Card.Root>
	{:else}
		<div class="flex flex-wrap items-center justify-between gap-3">
			<div class="grid gap-1">
				<div class="flex flex-wrap items-center gap-2">
					<h2 class="text-lg font-semibold">{client.name || client.clientId}</h2>
					<Badge variant="secondary">{client.kind}</Badge>
					<span class="text-sm text-muted-foreground">{client.version}</span>
					<StatusBadge state={cs} desiredRunning={client.desiredRunning} />
					<UpdateBadge {client} />
					{#if cs?.status === ContainerStatus.RUNNING}
						<Badge
							variant="outline"
							class={paired?.online ? 'text-green-700 dark:text-green-400' : 'text-muted-foreground'}
						>
							{paired?.online ? 'Connected' : 'Not connected'}
						</Badge>
					{/if}
				</div>
				<div class="flex flex-wrap gap-x-4 text-xs text-muted-foreground">
					<Uptime state={cs} />
					{#if (cs?.restartCount ?? 0) > 0}<span>Restarted {cs?.restartCount} times</span>{/if}
				</div>
			</div>
			<div class="flex flex-wrap gap-2">
				<LifecycleButtons {client} />
				<Button class="cursor-pointer" variant="outline" size="sm" onclick={() => (uninstalling = true)}
					>Uninstall</Button
				>
			</div>
		</div>

		{#if cs?.status === ContainerStatus.PULLING}
			<PullProgress pull={cs.pull} />
		{/if}
		{#if cs?.error}
			<p class="text-sm text-destructive break-words">{cs.error}</p>
		{/if}

		<Card.Root>
			<Card.Header><Card.Title class="text-base">Details</Card.Title></Card.Header>
			<Card.Content>
				<dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
					<dt class="text-muted-foreground">Client id</dt>
					<dd class="font-mono break-all">{client.clientId}</dd>
					<dt class="text-muted-foreground">Woodhouse client</dt>
					<dd class="break-all">
						<span class="font-mono">{client.woodhouseClientId || client.clientId}</span>
						<a href="/settings/clients" class="ml-1 text-xs underline underline-offset-2">Clients</a>
					</dd>
					<dt class="text-muted-foreground">Image</dt>
					<dd class="font-mono text-xs break-all">{client.image}</dd>
					<dt class="text-muted-foreground">Installed</dt>
					<dd>{formatTime(client.installedAtMs)}</dd>
					<dt class="text-muted-foreground">Changed</dt>
					<dd>{formatTime(client.updatedAtMs)}</dd>
					{#if cs?.startedAtMs}
						<dt class="text-muted-foreground">Started</dt>
						<dd>{formatTime(cs.startedAtMs)}</dd>
					{/if}
				</dl>
			</Card.Content>
		</Card.Root>

		{#if companions.length > 0}
			<Card.Root id="companions">
				<Card.Header><Card.Title class="text-base">Companions</Card.Title></Card.Header>
				<Card.Content><CompanionList {client} {schemaJson} /></Card.Content>
			</Card.Root>
		{/if}

		<Card.Root id="updates">
			<Card.Header><Card.Title class="text-base">Updates</Card.Title></Card.Header>
			<Card.Content>
				{#key (client.update?.availableVersion ?? '') + ':' + (client.update?.state === UpdateState.NEEDS_APPROVAL)}
					<UpdateSection {client} canEdit={$userData.role === 'admin'} />
				{/key}
			</Card.Content>
		</Card.Root>

		<Card.Root>
			<Card.Header><Card.Title class="text-base">Permissions</Card.Title></Card.Header>
			<Card.Content class="grid gap-4">
				<PermissionsList permissions={client.permissions} />
				{#if companions.length > 0}
					<CompanionPermissions {companions} {schemaJson} />
				{/if}
			</Card.Content>
		</Card.Root>

		{#if (client.permissions?.ports ?? []).length > 0}
			<Card.Root id="firewall">
				<Card.Header><Card.Title class="text-base">Firewall</Card.Title></Card.Header>
				<Card.Content><FirewallSection {client} /></Card.Content>
			</Card.Root>
		{/if}

		<Card.Root id="settings">
			<Card.Header><Card.Title class="text-base">Settings</Card.Title></Card.Header>
			<Card.Content>
				{#if !schemaReady}
					<Skeleton class="h-16 w-full" />
				{:else}
					{#key client.updatedAtMs + ':' + (schemaJson ?? '-')}
						<SettingsSection {client} {schemaJson} />
					{/key}
				{/if}
			</Card.Content>
		</Card.Root>

		<Card.Root id="logs">
			<Card.Header><Card.Title class="text-base">Logs</Card.Title></Card.Header>
			<Card.Content class="grid gap-2">
				{#if enabledCompanions.length > 0}
					<div>
						<NativeSelect aria-label="Container" value={logsId} onchange={(e) => (chosenLogs = e.currentTarget.value)}>
							<option value="">{client.name || client.clientId}</option>
							{#each enabledCompanions as ic (ic.companion?.id)}
								<option value={ic.companion?.id}>{companionName(ic.companion)}</option>
							{/each}
						</NativeSelect>
					</div>
				{/if}
				<LogsView
					clientId={client.clientId}
					companionId={logsId}
					restartToken={(logsState?.containerId ?? '') + ':' + (logsState?.startedAtMs ?? 0n)}
				/>
			</Card.Content>
		</Card.Root>
	{/if}
</main>

{#if uninstalling && client}
	<UninstallDialog {client} onClose={() => (uninstalling = false)} onUninstalled={() => goto('/settings/store')} />
{/if}
