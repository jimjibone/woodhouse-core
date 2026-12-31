<script lang="ts">
	import { untrack } from 'svelte';
	import { goto } from '$app/navigation';
	import { toast } from 'svelte-sonner';
	import ChevronDownIcon from '@lucide/svelte/icons/chevron-down';
	import type { CatalogueClient } from '$lib/api/v2/clients/install_service_pb';
	import Button from '$lib/components/ui/button/button.svelte';
	import { Checkbox } from '$lib/components/ui/checkbox';
	import * as Collapsible from '$lib/components/ui/collapsible';
	import * as Field from '$lib/components/ui/field';
	import Input from '$lib/components/ui/input/input.svelte';
	import { NativeSelect } from '$lib/components/ui/native-select';
	import Dialog from '$lib/components/wh/ui/dialog.svelte';
	import { InstallServiceClient, errorMessage, isAlreadyExists, isInvalidArgument } from '$lib/stores/install-client';
	import CompanionDevicePaths from './companion-device-paths.svelte';
	import CompanionPermissions from './companion-permissions.svelte';
	import { companionDeviceList, companionDevicePaths, companionOn } from './companions';
	import DevicePaths from './device-paths.svelte';
	import PermissionsList from './permissions-list.svelte';
	import { parseSchema, type ConfigValues } from './schema';
	import SettingsForm from './settings-form.svelte';
	import { isUsable, newestCompatible } from './versions';

	let { entry, onClose }: { entry: CatalogueClient; onClose: () => void } = $props();

	let open = $state(true);
	$effect(() => {
		if (!open) onClose();
	});

	type Step = 'permissions' | 'settings' | 'devices';

	let version = $state(untrack(() => newestCompatible(entry.versions)?.version ?? ''));
	let woodhouseClientId = $state('');
	let accepted = $state(false);
	let devicePaths = $state<string[]>([]);
	let companionPaths = $state<Record<string, string[]>>({});
	// The string settings as currently entered.
	let values = $state<ConfigValues>({});
	let showDeviceErrors = $state(false);
	let stepIndex = $state(0);
	let busy = $state(false);
	let error = $state('');
	let settingsError = $state('');
	// Set to the conflicting client id when core says a paired client with
	// that id already exists.
	let takeover = $state<string | undefined>(undefined);

	let form = $state<SettingsForm | undefined>(undefined);

	const ver = $derived(entry.versions.find((v) => v.version === version));
	const devices = $derived(ver?.permissions?.devices ?? []);
	const parsed = $derived(parseSchema(ver?.configSchemaJson));
	const hasSettings = $derived(parsed.fields.length > 0 || parsed.rawWhole);
	const companions = $derived(ver?.companions ?? []);
	// Companions the entered settings turn on, that need devices.
	const deviceCompanions = $derived(
		companions.filter((c) => companionOn(c, values) && companionDeviceList(c).length > 0)
	);
	const hasDevices = $derived(devices.length > 0 || deviceCompanions.length > 0);
	const steps = $derived<Step[]>([
		'permissions',
		...(hasSettings ? (['settings'] as Step[]) : []),
		...(hasDevices ? (['devices'] as Step[]) : [])
	]);
	// The number of steps changes with the settings.
	const current = $derived(Math.min(stepIndex, steps.length - 1));
	const step = $derived(steps[current]);
	const last = $derived(current >= steps.length - 1);
	const effectiveId = $derived(woodhouseClientId.trim() || entry.id);

	const onVersionChange = () => {
		// Permissions and settings differ per version: start again.
		accepted = false;
		stepIndex = 0;
		devicePaths = [];
		companionPaths = {};
		values = {};
		error = '';
		settingsError = '';
	};

	const goTo = (s: Step) => {
		const i = steps.indexOf(s);
		if (i >= 0) stepIndex = i;
	};

	const install = async (adopt: boolean) => {
		error = '';
		settingsError = '';

		let configJson = '';
		if (hasSettings) {
			const cfg = form?.submit();
			if (cfg === undefined) {
				goTo('settings');
				return;
			}
			configJson = cfg;
		}
		const paths = devices.map((_, i) => (devicePaths[i] ?? '').trim());
		const helpers = companionDevicePaths(deviceCompanions, companionPaths);
		if (paths.some((p) => p === '') || !helpers.complete) {
			showDeviceErrors = true;
			goTo('devices');
			return;
		}

		busy = true;
		try {
			const res = await InstallServiceClient.install({
				clientId: entry.id,
				version,
				configJson,
				devicePaths: paths,
				companionDevices: helpers.list,
				acceptPermissions: accepted,
				woodhouseClientId: adopt ? (takeover ?? effectiveId) : woodhouseClientId.trim()
			});
			toast.success(`${entry.name || entry.id} installed`);
			open = false;
			goto('/settings/store/' + encodeURIComponent(res.client?.clientId ?? entry.id));
		} catch (err) {
			const msg = errorMessage(err);
			if (isAlreadyExists(err) && msg.includes('take it over')) {
				takeover = effectiveId;
			} else if (isInvalidArgument(err) && hasSettings) {
				settingsError = msg;
				goTo('settings');
			} else {
				error = msg;
			}
		} finally {
			busy = false;
		}
	};

	const next = () => {
		// Settings are checked before moving on, not only at Install.
		if (step === 'settings' && form?.submit() === undefined) return;
		if (last) install(false);
		else stepIndex = current + 1;
	};
</script>

<Dialog title={takeover ? 'Client already exists' : `Install ${entry.name || entry.id}`} bind:open>
	{#if takeover}
		<div class="grid gap-4">
			<p class="text-sm">
				A client with the id <span class="font-mono">{takeover}</span> is already paired with core. It is probably running
				outside the store, started by hand.
			</p>
			<p class="text-sm text-muted-foreground">
				Taking it over installs this client under that id. The old process loses access to core as soon as the new one
				pairs, and must be stopped by hand. Its devices are kept and carry over to the new client.
			</p>
			{#if error}<Field.Error>{error}</Field.Error>{/if}
			<div class="flex justify-end gap-2">
				<Button class="cursor-pointer" variant="outline" disabled={busy} onclick={() => (open = false)}>Cancel</Button>
				<Button class="cursor-pointer" disabled={busy} onclick={() => install(true)}>
					{busy ? 'Installing...' : 'Take over'}
				</Button>
			</div>
		</div>
	{/if}
	<div class:hidden={!!takeover} class="grid gap-4">
		<div class="text-xs text-muted-foreground">
			Step {current + 1} of {steps.length}
			{#if version}- version {version}{/if}
		</div>

		<div class:hidden={step !== 'permissions'} class="grid gap-4">
			<div class="grid gap-2">
				<h3 class="text-sm font-semibold">Permissions</h3>
				<p class="text-sm text-muted-foreground">
					{entry.name || entry.id} runs in a container and is allowed only the following.
				</p>
				<PermissionsList permissions={ver?.permissions} />
			</div>

			{#if companions.length > 0}
				<div class="grid gap-2">
					<h3 class="text-sm font-semibold">Companions</h3>
					<CompanionPermissions {companions} schemaJson={ver?.configSchemaJson} />
				</div>
			{/if}

			<Field.Field orientation="horizontal">
				<Checkbox id="accept-permissions" bind:checked={accepted} />
				<Field.Label for="accept-permissions" class="cursor-pointer">
					I have read these permissions and allow them
				</Field.Label>
			</Field.Field>

			<Collapsible.Root>
				<Collapsible.Trigger class="flex cursor-pointer items-center gap-1 text-sm text-muted-foreground">
					<ChevronDownIcon class="size-4" /> Advanced
				</Collapsible.Trigger>
				<Collapsible.Content>
					<Field.Group class="pt-3">
						<Field.Field>
							<Field.Label for="install-version">Version</Field.Label>
							<NativeSelect id="install-version" bind:value={version} onchange={onVersionChange}>
								{#each entry.versions as v (v.version)}
									<option value={v.version} disabled={!isUsable(v)}>
										{v.version}{v.revoked ? ' (revoked)' : ''}{!v.compatible
											? ` (${v.incompatibleReason || 'not compatible'})`
											: ''}
									</option>
								{/each}
							</NativeSelect>
							<Field.Description>The newest compatible version is selected.</Field.Description>
						</Field.Field>
						<Field.Field>
							<Field.Label for="install-wid">Woodhouse client id</Field.Label>
							<Input
								id="install-wid"
								type="text"
								placeholder={entry.id}
								autocomplete="off"
								spellcheck={false}
								bind:value={woodhouseClientId}
							/>
							<Field.Description>
								The id the client uses with core. Leave empty to use {entry.id}. Entering the id of a client that is
								already paired takes that client over.
							</Field.Description>
						</Field.Field>
					</Field.Group>
				</Collapsible.Content>
			</Collapsible.Root>
		</div>

		{#if hasSettings}
			<div class:hidden={step !== 'settings'} class="grid gap-3">
				<h3 class="text-sm font-semibold">Settings</h3>
				{#key version}
					<SettingsForm
						bind:this={form}
						schemaJson={ver?.configSchemaJson}
						serverError={settingsError}
						onValues={(v) => (values = v)}
					/>
				{/key}
			</div>
		{/if}

		{#if hasDevices}
			<div class:hidden={step !== 'devices'} class="grid gap-3">
				<h3 class="text-sm font-semibold">Devices</h3>
				<p class="text-sm text-muted-foreground">
					Which host device is given to {deviceCompanions.length > 0 ? 'each container' : 'the client'} for each permission.
				</p>
				{#if devices.length > 0}
					<div class="grid gap-2">
						{#if deviceCompanions.length > 0}
							<h4 class="text-sm font-medium">{entry.name || entry.id}</h4>
						{/if}
						<DevicePaths {devices} bind:paths={devicePaths} showErrors={showDeviceErrors} />
					</div>
				{/if}
				<CompanionDevicePaths companions={deviceCompanions} bind:paths={companionPaths} showErrors={showDeviceErrors} />
			</div>
		{/if}

		{#if error}<Field.Error>{error}</Field.Error>{/if}

		<div class="flex justify-end gap-2">
			<Button class="cursor-pointer" variant="outline" disabled={busy} onclick={() => (open = false)}>Cancel</Button>
			{#if current > 0}
				<Button class="cursor-pointer" variant="outline" disabled={busy} onclick={() => (stepIndex = current - 1)}
					>Back</Button
				>
			{/if}
			<Button class="cursor-pointer" disabled={busy || !accepted || !ver} onclick={next}>
				{last ? (busy ? 'Installing...' : 'Install') : 'Next'}
			</Button>
		</div>
	</div>
</Dialog>
