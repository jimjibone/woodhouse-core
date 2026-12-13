<script lang="ts">
	import { untrack } from 'svelte';
	import { toast } from 'svelte-sonner';
	import type { InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Field from '$lib/components/ui/field';
	import { InstallServiceClient, errorMessage, isInvalidArgument } from '$lib/stores/install-client';
	import DevicePaths from './device-paths.svelte';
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

	const save = async () => {
		serverError = '';
		error = '';
		const cfg = form?.submit();
		if (cfg === undefined) return;
		const devicePaths = devices.map((_, i) => (paths[i] ?? '').trim());
		if (devicePaths.some((p) => p === '')) {
			showDeviceErrors = true;
			return;
		}
		busy = true;
		try {
			await InstallServiceClient.configureClient({
				clientId: client.clientId,
				configJson: cfg,
				devicePaths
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
	<SettingsForm bind:this={form} {schemaJson} configJson={client.configJson} {serverError} />

	{#if devices.length > 0}
		<div class="grid gap-2">
			<h3 class="text-sm font-semibold">Devices</h3>
			<DevicePaths {devices} bind:paths showErrors={showDeviceErrors} />
		</div>
	{/if}

	{#if error}<Field.Error>{error}</Field.Error>{/if}

	{#if !(form?.empty ?? true) || devices.length > 0}
		<div class="grid gap-2">
			<p class="text-xs text-muted-foreground">
				Saving recreates the container with the new settings. The client restarts briefly; its data is kept.
			</p>
			<div>
				<Button class="cursor-pointer" disabled={busy} onclick={save}>{busy ? 'Saving...' : 'Save and restart'}</Button>
			</div>
		</div>
	{/if}
</div>
