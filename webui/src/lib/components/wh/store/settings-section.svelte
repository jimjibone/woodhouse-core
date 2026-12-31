<script lang="ts">
	import { untrack } from 'svelte';
	import { toast } from 'svelte-sonner';
	import type { InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import Button from '$lib/components/ui/button/button.svelte';
	import { Checkbox } from '$lib/components/ui/checkbox';
	import * as Field from '$lib/components/ui/field';
	import { InstallServiceClient, errorMessage, isInvalidArgument } from '$lib/stores/install-client';
	import CompanionDevicePaths from './companion-device-paths.svelte';
	import CompanionPermissions from './companion-permissions.svelte';
	import { companionDeviceList, companionDevicePaths, companionName, liveCompanionOn } from './companions';
	import DevicePaths from './device-paths.svelte';
	import type { ConfigValues } from './schema';
	import SettingsForm from './settings-form.svelte';

	// Edits an installed client's settings and device paths. Mount it again
	// (with {#key}) when the client's stored config changes.
	let {
		client,
		// The schema of the installed version; undefined when the catalogue
		// does not know it.
		schemaJson
	}: { client: InstalledClient; schemaJson: string | undefined } = $props();

	const devices = $derived(client.permissions?.devices ?? []);
	let paths = $state<string[]>(untrack(() => [...client.devicePaths]));
	let form = $state<SettingsForm | undefined>(undefined);
	let busy = $state(false);
	let showDeviceErrors = $state(false);
	let serverError = $state('');
	let error = $state('');

	// Unset until the form reports, and then core's own view applies.
	let values = $state<ConfigValues | undefined>(undefined);
	const companions = $derived(
		client.companions.flatMap((ic) =>
			ic.companion ? [{ companion: ic.companion, was: ic.enabled, on: liveCompanionOn(ic, values, schemaJson) }] : []
		)
	);
	const on = $derived(companions.filter((c) => c.on).map((c) => c.companion));
	const turnedOn = $derived(companions.filter((c) => c.on && !c.was).map((c) => c.companion));
	const turnedOff = $derived(companions.filter((c) => !c.on && c.was).map((c) => c.companion));
	const hasCompanionDevices = $derived(on.some((c) => companionDeviceList(c).length > 0));
	let companionPaths = $state<Record<string, string[]>>({});

	// Unchecked again whenever another set of companions would be turned on.
	const turnedOnKey = $derived(turnedOn.map((c) => c.id).join(' '));
	let accepted = $derived.by(() => {
		void turnedOnKey;
		return false;
	});
	const acceptId = $props.id();

	const save = async () => {
		serverError = '';
		error = '';
		const cfg = form?.submit();
		if (cfg === undefined) return;
		const devicePaths = devices.map((_, i) => (paths[i] ?? '').trim());
		const helpers = companionDevicePaths(on, companionPaths);
		if (devicePaths.some((p) => p === '') || !helpers.complete) {
			showDeviceErrors = true;
			return;
		}
		busy = true;
		try {
			await InstallServiceClient.configureClient({
				clientId: client.clientId,
				configJson: cfg,
				devicePaths,
				companionDevices: helpers.list,
				acceptPermissions: turnedOn.length > 0 && accepted
			});
			toast.success('Settings saved', { description: 'The client was restarted with the new settings.' });
		} catch (err) {
			if (isInvalidArgument(err)) serverError = errorMessage(err);
			else error = errorMessage(err);
		} finally {
			busy = false;
		}
	};
</script>

<div class="grid gap-4">
	<SettingsForm
		bind:this={form}
		{schemaJson}
		configJson={client.configJson}
		{serverError}
		onValues={(v) => (values = v)}
	/>

	{#if devices.length > 0 || hasCompanionDevices}
		<div class="grid gap-2">
			<h3 class="text-sm font-semibold">Devices</h3>
			{#if devices.length > 0}
				{#if hasCompanionDevices}
					<h4 class="text-sm font-medium">{client.name || client.clientId}</h4>
				{/if}
				<DevicePaths {devices} bind:paths showErrors={showDeviceErrors} />
			{/if}
			<CompanionDevicePaths
				companions={on}
				prefill={client.companions}
				bind:paths={companionPaths}
				showErrors={showDeviceErrors}
			/>
		</div>
	{/if}

	{#each turnedOff as c (c.id)}
		<p class="text-sm" data-testid="companion-turned-off">
			Saving stops {companionName(c)}. Its data is kept.
		</p>
	{/each}

	{#if error}<Field.Error>{error}</Field.Error>{/if}

	{#if !(form?.empty ?? true) || devices.length > 0 || hasCompanionDevices || turnedOn.length > 0}
		<div class="grid gap-2">
			<p class="text-xs text-muted-foreground">
				Saving recreates the container with the new settings. The client restarts briefly; its data is kept.
			</p>
			{#if turnedOn.length > 0}
				<div class="grid gap-3 py-2" data-testid="companion-approval">
					<p class="text-sm">Saving turns on:</p>
					<CompanionPermissions companions={turnedOn} {schemaJson} />
					<Field.Field orientation="horizontal">
						<Checkbox id="accept-companions-{acceptId}" bind:checked={accepted} />
						<Field.Label for="accept-companions-{acceptId}" class="cursor-pointer">
							I have read these permissions and allow them
						</Field.Label>
					</Field.Field>
				</div>
			{/if}
			<div>
				<Button class="cursor-pointer" disabled={busy || (turnedOn.length > 0 && !accepted)} onclick={save}
					>{busy ? 'Saving...' : 'Save and restart'}</Button
				>
			</div>
		</div>
	{/if}
</div>
