<script lang="ts">
	import { onDestroy } from 'svelte';
	import { page } from '$app/state';
	import { goto } from '$app/navigation';
	import { DevicesStore, type DevicesStoreDevice } from '$lib/stores/devices-stream';
	import { DeviceEvents, EndpointSection } from '$lib/components/wh/device';
	import { HistorySection } from '$lib/components/wh/history';
	import { HistorySelectorSchema } from '$lib/api/v2/clients/history_service_pb';
	import { create } from '@bufbuild/protobuf';
	import {
		Device_DeviceType,
		EndpointSchema,
		Service_ServiceType,
		ActionResponse_ActionStatus
	} from '$lib/api/v2/clients/client_service_pb';
	import { toJsonString } from '@bufbuild/protobuf';
	import { valueToDate } from '$lib/tools/time';
	import { field, findAttr, isWritable, iterServices, sortedEndpoints, textValue } from '$lib/device';
	import { userData } from '$lib/stores/auth-store';
	import { useConnectionContext } from '$lib/stores/connection-status.svelte';
	import { SendActionRequest, SendRemoveDeviceRequest } from '$lib/stores/requests';
	import Button from '$lib/components/ui/button/button.svelte';
	import Dialog from '$lib/components/wh/ui/dialog.svelte';
	import * as Field from '$lib/components/ui/field/index.js';
	import * as Collapsible from '$lib/components/ui/collapsible/index.js';
	import Input from '$lib/components/ui/input/input.svelte';
	import TimeSince from '$lib/components/wh/ui/time-since.svelte';
	import { type ConnectError } from '@connectrpc/connect';
	import { toSentenceCase } from '$lib/tools/headline-case';
	import { cn } from '$lib/utils';
	import {
		Trash2Icon,
		ChevronRightIcon,
		ComponentIcon,
		BatteryWarningIcon,
		BatteryLowIcon,
		BatteryMediumIcon,
		BatteryFullIcon,
		LayersIcon,
		PencilIcon
	} from '@lucide/svelte';

	const deviceID = page.params.slug;
	const connStatus = useConnectionContext();

	let connected = $state(false);
	let backoff = $state(0);
	let eventsLost = $state(false);
	let dev = $state.raw<DevicesStoreDevice | undefined>(undefined);

	onDestroy(
		DevicesStore.subscribe((store) => {
			connected = store.connected;
			backoff = store.backoff;
			eventsLost = store.eventsLost;
			connStatus.set(store.connected, !store.connected && store.backoff > 0);
			dev = store.devices.find((it) => it.id === deviceID);
		})
	);
	onDestroy(() => connStatus.reset());

	let removeConfirmOpen = $state(false);
	let removeError = $state<ConnectError | null>(null);
	let removing = $state(false);
	let rawOpen = $state(false);

	// Endpoint labels are renamed by admins. The server is the enforcement
	// point; this only keeps the control away from users who cannot use it.
	const isAdmin = $derived($userData.role === 'admin');

	const endpoints = $derived(dev ? sortedEndpoints(dev.endpoints) : []);

	// History is selected by device ID, which never changes for this page, so
	// the selector objects are created once.
	const historySelector = create(HistorySelectorSchema, { deviceIds: [deviceID ?? ''] });
	const markerSelector = create(HistorySelectorSchema, {
		deviceIds: [deviceID ?? ''],
		serviceTypes: [Service_ServiceType.BUTTON, Service_ServiceType.ROTARY, Service_ServiceType.CAMERA]
	});
	// Buttons, rotaries and cameras report through events, not attributes, so
	// their events are drawn as markers on the charts.
	const hasEventSources = $derived(
		dev
			? [...iterServices(dev)].some(({ service }) =>
					[Service_ServiceType.BUTTON, Service_ServiceType.ROTARY, Service_ServiceType.CAMERA].includes(service.typ)
				)
			: false
	);

	// Renaming is only offered when the device's info service reports the name
	// attribute as writable; bridges that support rename advertise this.
	const infoMatch = $derived(
		dev ? [...iterServices(dev)].find(({ service }) => service.typ === Service_ServiceType.INFO) : undefined
	);
	const infoService = $derived(infoMatch?.service);
	const canRename = $derived.by(() => {
		const nameAttr = infoService ? findAttr(infoService, 'name') : undefined;
		return nameAttr !== undefined && isWritable(nameAttr);
	});

	let renameOpen = $state(false);
	let newName = $state('');
	let renaming = $state(false);
	let renameError = $state<string | null>(null);

	async function handleRename(event: SubmitEvent) {
		event.preventDefault();
		const value = newName.trim();
		if (!infoService || !infoMatch || !value) return;
		renaming = true;
		renameError = null;
		await SendActionRequest(
			deviceID!,
			infoMatch.endpoint.id,
			infoService.id,
			{ case: 'write', values: [field('name', textValue(value))] },
			(response) => {
				if (response.status >= ActionResponse_ActionStatus.COMPLETE) {
					renaming = false;
					if (response.status === ActionResponse_ActionStatus.COMPLETE) {
						// The displayed name updates via the devices stream once the
						// bridge confirms the rename.
						renameOpen = false;
					} else {
						renameError = response.details || 'rename failed';
					}
				}
			}
		);
	}

	async function handleRemove() {
		removing = true;
		removeError = null;
		const err = await SendRemoveDeviceRequest(deviceID!);
		removing = false;
		if (err) {
			removeError = err;
		} else {
			removeConfirmOpen = false;
			goto('/devices');
		}
	}
</script>

<main class="grid gap-6">
	{#if dev}
		{@const deviceName = dev.name ? dev.name : dev.id}

		<!-- Header -->
		<div class="flex items-start justify-between gap-4">
			<div class="grid gap-1.5 min-w-0">
				<h1 class={cn('text-2xl font-bold leading-tight truncate', !dev.name && 'font-mono')}>
					{deviceName}
					{#if dev.typ === Device_DeviceType.GROUPED}
						<LayersIcon class="inline-block size-5 mb-1 text-muted-foreground" role="img" aria-label="Group" />
					{/if}
				</h1>
				<div class="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
					<span class="flex items-center gap-1.5">
						<span class={cn('size-2 rounded-full shrink-0', dev.online ? 'bg-green-500' : 'bg-muted-foreground/40')}
						></span>
						<span class={dev.online ? 'text-green-600' : 'text-muted-foreground'}>
							{dev.online ? 'Online' : 'Offline'}
						</span>
					</span>
					{#if dev.batteryLevel}
						<span class="text-muted-foreground/40">·</span>
						<span
							class={cn(
								'flex items-center gap-1',
								dev.batteryLevel < 20
									? 'text-red-500'
									: dev.batteryLevel < 33
										? 'text-orange-500'
										: 'text-muted-foreground'
							)}
						>
							{#if dev.batteryLevel < 20}
								<BatteryWarningIcon class="size-4" />
							{:else if dev.batteryLevel < 33}
								<BatteryLowIcon class="size-4" />
							{:else if dev.batteryLevel < 66}
								<BatteryMediumIcon class="size-4" />
							{:else}
								<BatteryFullIcon class="size-4" />
							{/if}
							{Number(dev.batteryLevel)}%
						</span>
					{/if}
					{#if dev.lastSeen}
						<span class="text-muted-foreground/40">·</span>
						<span class="text-muted-foreground">Last seen</span>
						<TimeSince past={valueToDate(dev.lastSeen)} />
					{/if}
				</div>
			</div>
			<div class="flex items-center gap-2 shrink-0">
				{#if canRename}
					<Button
						variant="secondary"
						size="icon"
						class="size-8 cursor-pointer"
						aria-label="Rename device"
						onclick={() => {
							renameError = null;
							newName = dev?.name ?? '';
							renameOpen = true;
						}}
					>
						<PencilIcon />
					</Button>
				{/if}
				<Button
					variant="destructive"
					size="icon"
					class="size-8 cursor-pointer"
					onclick={() => {
						removeError = null;
						removeConfirmOpen = true;
					}}
				>
					<Trash2Icon />
				</Button>
			</div>
		</div>

		<!-- Device Info Card -->
		<div class="rounded-xl border bg-card/50 p-4 shadow-sm">
			<div class="grid gap-2.5">
				{#if dev.name}
					<div class="grid grid-cols-[9rem_1fr] items-baseline gap-2">
						<span class="text-sm text-muted-foreground shrink-0">Device Name</span>
						<span class="text-sm">{dev.name}</span>
					</div>
				{/if}
				<div class="grid grid-cols-[9rem_1fr] items-baseline gap-2">
					<span class="text-sm text-muted-foreground shrink-0">Device ID</span>
					<span class="font-mono text-sm break-all">{dev.id}</span>
				</div>
				<div class="grid grid-cols-[9rem_1fr] items-baseline gap-2">
					<span class="text-sm text-muted-foreground shrink-0">Client ID</span>
					<span class="font-mono text-sm break-all">{dev.clientID || 'Unknown'}</span>
				</div>
			</div>
		</div>

		<!-- Services -->
		<!-- The root endpoint first and untitled, then one titled section per other endpoint. -->
		{#if endpoints.length > 0}
			<div class="grid gap-3">
				<h2 class="text-sm font-medium text-muted-foreground">Services</h2>
				{#each endpoints as endpoint (endpoint.id)}
					<EndpointSection device={dev} {endpoint} editable={isAdmin} />
				{/each}
			</div>
		{/if}

		<!-- History: charts, plus the recorded events and actions -->
		<HistorySection
			selector={historySelector}
			devices={[dev]}
			moreTitle="Diagnostics"
			markerSelector={hasEventSources ? markerSelector : undefined}
		/>

		<!-- Recent events -->
		<div class="grid gap-3">
			<h2 class="text-sm font-medium text-muted-foreground">Recent events</h2>
			<DeviceEvents device={dev} {eventsLost} />
		</div>

		<!-- Raw JSON (collapsible) -->
		<Collapsible.Root bind:open={rawOpen}>
			<Collapsible.Trigger
				class="flex items-center gap-1.5 text-sm text-muted-foreground hover:text-foreground transition-colors cursor-pointer select-none"
			>
				<ChevronRightIcon class={cn('size-4 transition-transform duration-200', rawOpen && 'rotate-90')} />
				Raw endpoint data
			</Collapsible.Trigger>
			<Collapsible.Content class="grid gap-2 pt-3">
				{#each endpoints as endpoint (endpoint.id)}
					<div class="min-w-0 overflow-x-auto font-mono bg-muted px-4 py-3 rounded-lg whitespace-pre text-xs">
						{toJsonString(EndpointSchema, endpoint, { prettySpaces: 2 })}
					</div>
				{/each}
			</Collapsible.Content>
		</Collapsible.Root>

		<!-- Rename Device Dialog -->
		<Dialog bind:open={renameOpen} title="Rename Device">
			<form onsubmit={handleRename} class="flex flex-col gap-4 pt-2">
				<Input
					type="text"
					placeholder="Device name"
					autocomplete="off"
					bind:value={newName}
					disabled={renaming}
					required
				/>

				{#if renameError}
					<Field.Error>{toSentenceCase(renameError)}</Field.Error>
				{/if}

				<div class="flex gap-2 justify-end">
					<Button
						type="button"
						variant="secondary"
						class="cursor-pointer"
						onclick={() => (renameOpen = false)}
						disabled={renaming}
					>
						Cancel
					</Button>
					<Button type="submit" class="cursor-pointer" disabled={renaming || !newName.trim() || newName.trim() === dev.name}>
						{renaming ? 'Renaming…' : 'Rename'}
					</Button>
				</div>
			</form>
		</Dialog>

		<!-- Remove Device Dialog -->
		<Dialog bind:open={removeConfirmOpen} title="Remove Device">
			<div class="flex flex-col gap-4 pt-2">
				<p class="text-sm text-muted-foreground">
					Are you sure you want to remove <strong class="text-foreground">{deviceName}</strong>? This action cannot be
					undone.
				</p>

				{#if removeError}
					<Field.Error>{toSentenceCase(removeError.rawMessage)}</Field.Error>
				{/if}

				<div class="flex gap-2 justify-end">
					<Button
						variant="secondary"
						class="cursor-pointer"
						onclick={() => (removeConfirmOpen = false)}
						disabled={removing}
					>
						Cancel
					</Button>
					<Button variant="destructive" class="cursor-pointer" onclick={handleRemove} disabled={removing}>
						{removing ? 'Removing…' : 'Remove Device'}
					</Button>
				</div>
			</div>
		</Dialog>
	{:else}
		<!-- Device Not Found -->
		<div class="rounded-xl border bg-card/50 p-4 shadow-sm grid gap-3">
			<h2 class="font-semibold">Device not found</h2>
			<div class="grid gap-2">
				<div class="grid grid-cols-[9rem_1fr] items-baseline gap-2">
					<span class="text-sm text-muted-foreground shrink-0">Device ID</span>
					<span class="font-mono text-sm break-all">{deviceID}</span>
				</div>
				<div class="grid grid-cols-[9rem_1fr] items-baseline gap-2">
					<span class="text-sm text-muted-foreground shrink-0">Server</span>
					<span class="font-mono text-sm">
						{connected ? 'Connected' : 'Disconnected (backoff=' + backoff + 'ms)'}
					</span>
				</div>
			</div>
		</div>
	{/if}
</main>
