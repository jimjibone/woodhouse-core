<script lang="ts">
	import { toast } from 'svelte-sonner';
	import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert';
	import { UpdatePhase, UpdateState, type InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import * as Alert from '$lib/components/ui/alert';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Field from '$lib/components/ui/field';
	import { Switch } from '$lib/components/ui/switch';
	import { InstallServiceClient, errorMessage, isInvalidArgument } from '$lib/stores/install-client';
	import CompanionDevicePaths from './companion-device-paths.svelte';
	import CompanionPermissions from './companion-permissions.svelte';
	import { companionDeviceList, companionDevicePaths, liveCompanionOn } from './companions';
	import DevicePaths from './device-paths.svelte';
	import { formatTime } from './format';
	import PermissionsList from './permissions-list.svelte';
	import PullProgress from './pull-progress.svelte';
	import RollbackDialog from './rollback-dialog.svelte';
	import type { ConfigValues } from './schema';
	import SettingsForm from './settings-form.svelte';

	// The body of the Updates card. Mount it again (with {#key}) when the
	// offered version changes, so the forms start from the new schema.
	let { client, canEdit }: { client: InstalledClient; canEdit: boolean } = $props();

	const u = $derived(client.update);
	const ustate = $derived(u?.state ?? UpdateState.NONE);
	const updating = $derived(ustate === UpdateState.UPDATING);
	const label = $derived(client.name || client.clientId);

	const phaseText = (p: UpdatePhase | undefined): string => {
		switch (p) {
			case UpdatePhase.PULLING:
				return 'Downloading the new version. The current one keeps running.';
			case UpdatePhase.STOPPING:
				return 'Stopping the client.';
			case UpdatePhase.SNAPSHOT:
				return 'Saving a copy of its data.';
			case UpdatePhase.STARTING:
				return 'Starting the new version.';
			case UpdatePhase.HEALTH_CHECK:
				return 'Checking that the new version connects and stays up. This takes a few minutes.';
			case UpdatePhase.ROLLING_BACK:
				return 'Rolling back to the previous version.';
		}
		return 'Working.';
	};

	let busy = $state(false);
	let error = $state('');
	let settingsError = $state('');
	let showDeviceErrors = $state(false);
	let rollingBack = $state(false);
	let paths = $state<string[]>([]);
	let form = $state<SettingsForm | undefined>(undefined);

	const newDevices = $derived(u?.availablePermissions?.devices ?? []);
	const increase = $derived(u?.permissionIncrease ?? []);
	// The string settings of the needs_config form, once it reports.
	let values = $state<ConfigValues | undefined>(undefined);
	let companionPaths = $state<Record<string, string[]>>({});
	// The companions the new version would run.
	const onCompanions = $derived(
		(u?.availableCompanions ?? []).filter((ic) =>
			liveCompanionOn(ic, u?.needsConfig ? values : undefined, u?.availableConfigSchemaJson || undefined)
		)
	);
	const companions = $derived(onCompanions.flatMap((ic) => (ic.companion ? [ic.companion] : [])));
	// Those still missing a device path.
	const deviceCompanions = $derived(
		onCompanions.flatMap((ic) =>
			ic.companion && companionDeviceList(ic.companion).some((_, i) => !ic.devicePaths[i]) ? [ic.companion] : []
		)
	);
	const askOwnDevices = $derived(u?.needsDevicePaths === true && newDevices.length > 0);

	const reasons = $derived(u?.approvalReasons ?? []);
	// Approval reasons that are not the permission increase.
	const otherReasons = $derived(reasons.filter((r) => !increase.includes(r)));

	// An update that was rolled back asks for the same approval again.
	const needsApproval = $derived(
		ustate === UpdateState.NEEDS_APPROVAL || (ustate === UpdateState.ROLLED_BACK && reasons.length > 0)
	);

	const update = async () => {
		error = '';
		settingsError = '';
		let configJson = '';
		if (u?.needsConfig) {
			const cfg = form?.submit();
			if (cfg === undefined) return;
			configJson = cfg;
		}
		let devicePaths: string[] = [];
		if (u?.needsDevicePaths) {
			devicePaths = newDevices.map((_, i) => (paths[i] ?? '').trim());
			if (devicePaths.some((p) => p === '')) {
				showDeviceErrors = true;
				return;
			}
		}
		const helpers = companionDevicePaths(needsApproval ? deviceCompanions : [], companionPaths);
		if (!helpers.complete) {
			showDeviceErrors = true;
			return;
		}
		busy = true;
		try {
			await InstallServiceClient.update({
				clientId: client.clientId,
				version: u?.availableVersion ?? '',
				acceptPermissions: needsApproval,
				devicePaths,
				companionDevices: helpers.list,
				configJson
			});
			toast.success(`${label} updated to ${u?.availableVersion}`);
		} catch (err) {
			if (isInvalidArgument(err) && u?.needsConfig) settingsError = errorMessage(err);
			else {
				error = errorMessage(err);
				toast.error(`Could not update ${label}`, { description: errorMessage(err) });
			}
		} finally {
			busy = false;
		}
	};

	const dismiss = async () => {
		busy = true;
		error = '';
		try {
			await InstallServiceClient.dismissUpdate({ clientId: client.clientId, version: u?.availableVersion ?? '' });
			toast.success(`Version ${u?.availableVersion} dismissed`, {
				description: 'A newer version will be offered again.'
			});
		} catch (err) {
			error = errorMessage(err);
		} finally {
			busy = false;
		}
	};

	// The switch shows this, not the server's value directly: a failed save
	// leaves the server's value unchanged, so nothing else would move the
	// switch back. It follows the server again whenever that value changes.
	let autoOn = $derived(u?.autoUpdate ?? false);
	let savingAuto = $state(false);

	const setAuto = async (enabled: boolean) => {
		savingAuto = true;
		try {
			await InstallServiceClient.setAutoUpdate({ clientId: client.clientId, enabled });
		} catch (err) {
			autoOn = u?.autoUpdate ?? false;
			toast.error('Could not change automatic updates', { description: errorMessage(err) });
		} finally {
			savingAuto = false;
		}
	};

	const autoId = $props.id();
</script>

<div class="grid gap-4" data-testid="update-section">
	<dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
		<dt class="text-muted-foreground">Installed version</dt>
		<dd>{client.version}</dd>
		{#if u?.availableVersion}
			<dt class="text-muted-foreground">Available version</dt>
			<dd>{u.availableVersion}</dd>
		{/if}
	</dl>

	{#if u?.installedRevoked}
		<Alert.Root variant="destructive" data-testid="update-revoked">
			<TriangleAlertIcon />
			<Alert.Title>This version has been withdrawn</Alert.Title>
			<Alert.Description>
				The publisher has revoked the installed version {client.version}. Update to a newer version as soon as possible.
			</Alert.Description>
		</Alert.Root>
	{/if}

	{#if updating}
		<div class="grid gap-2" data-testid="update-progress">
			<p class="text-sm">
				Updating to {u?.targetVersion || u?.availableVersion}. {phaseText(u?.phase)}
			</p>
			{#if u?.phase === UpdatePhase.PULLING}
				<PullProgress pull={u.pull} />
			{/if}
		</div>
	{:else if ustate === UpdateState.NONE}
		<p class="text-sm text-muted-foreground">
			{u?.dismissedVersion
				? `Version ${u.dismissedVersion} was dismissed. A newer version will be offered when there is one.`
				: 'This client is up to date.'}
		</p>
	{:else if ustate === UpdateState.SCHEDULED}
		<p class="text-sm">
			Updates automatically in the <a href="/settings/system#window" class="underline underline-offset-2"
				>update window</a
			>{#if Number(u?.nextWindowMs ?? 0n) > 0}
				(next {formatTime(u?.nextWindowMs ?? 0n)}){/if}. The client restarts briefly.
			{#if u?.installedRevoked}
				Because the installed version was withdrawn, the update is applied straight away.
			{/if}
		</p>
	{:else if ustate === UpdateState.AVAILABLE}
		<p class="text-sm">
			Version {u?.availableVersion} is available. Automatic updates are off for this client, so it is not applied by
			itself.
		</p>
	{:else if ustate === UpdateState.BLOCKED}
		<Alert.Root variant="warning" data-testid="update-blocked">
			<TriangleAlertIcon />
			<Alert.Title>Version {u?.availableVersion} cannot be installed</Alert.Title>
			<Alert.Description>{u?.blockedReason}</Alert.Description>
		</Alert.Root>
	{/if}

	{#if (ustate === UpdateState.ROLLED_BACK || ustate === UpdateState.FAILED) && !updating}
		<Alert.Root variant={ustate === UpdateState.FAILED ? 'destructive' : 'warning'} data-testid="update-failed">
			<TriangleAlertIcon />
			<Alert.Title>
				{ustate === UpdateState.ROLLED_BACK
					? u?.lastError
						? `Version ${u?.failedVersion || u?.availableVersion} failed and was rolled back`
						: `Version ${u?.failedVersion || u?.availableVersion} was rolled back by an admin`
					: 'The last update did not complete'}
			</Alert.Title>
			<Alert.Description>
				{#if u?.lastError}<span class="break-words">{u.lastError}</span>{/if}
				{#if ustate === UpdateState.ROLLED_BACK}
					It is not retried automatically. A newer version is offered when there is one, or the update can be tried
					again.
				{/if}
			</Alert.Description>
		</Alert.Root>
	{/if}

	{#if needsApproval}
		<div class="grid gap-4" data-testid="update-approval">
			<p class="text-sm">Update to {u?.availableVersion} needs approval.</p>
			{#if increase.length > 0 || otherReasons.length > 0}
				<Alert.Root variant="warning">
					<TriangleAlertIcon />
					<Alert.Title>What changes</Alert.Title>
					<Alert.Description>
						<ul class="list-disc pl-4">
							{#each [...increase, ...otherReasons] as r, i (i)}
								<li>{r}</li>
							{/each}
						</ul>
					</Alert.Description>
				</Alert.Root>
			{/if}
			<div class="grid gap-2">
				<h3 class="text-sm font-semibold">Permissions of version {u?.availableVersion}</h3>
				<PermissionsList permissions={u?.availablePermissions} />
			</div>
			{#if companions.length > 0}
				<div class="grid gap-2">
					<h3 class="text-sm font-semibold">Companions of version {u?.availableVersion}</h3>
					<CompanionPermissions {companions} schemaJson={u?.availableConfigSchemaJson || undefined} />
				</div>
			{/if}
			{#if askOwnDevices || deviceCompanions.length > 0}
				<div class="grid gap-2">
					<h3 class="text-sm font-semibold">Devices</h3>
					<p class="text-sm text-muted-foreground">
						Which host device is given to {deviceCompanions.length > 0 ? 'each container' : 'the client'} for each permission.
					</p>
					{#if askOwnDevices}
						{#if deviceCompanions.length > 0}
							<h4 class="text-sm font-medium">{label}</h4>
						{/if}
						<DevicePaths devices={newDevices} bind:paths showErrors={showDeviceErrors} />
					{/if}
					<CompanionDevicePaths
						companions={deviceCompanions}
						prefill={u?.availableCompanions}
						bind:paths={companionPaths}
						showErrors={showDeviceErrors}
					/>
				</div>
			{/if}
			{#if u?.needsConfig}
				<div class="grid gap-2">
					<h3 class="text-sm font-semibold">Settings</h3>
					<p class="text-sm text-muted-foreground">
						The current settings do not fit this version{u.configError ? ': ' + u.configError : '.'}
					</p>
					<SettingsForm
						bind:this={form}
						schemaJson={u.availableConfigSchemaJson || undefined}
						configJson={client.configJson}
						serverError={settingsError}
						onValues={(v) => (values = v)}
					/>
				</div>
			{/if}
		</div>
	{/if}

	{#if error}<Field.Error>{error}</Field.Error>{/if}

	{#if canEdit}
		<div class="flex flex-wrap items-center gap-2">
			{#if ustate === UpdateState.AVAILABLE || ustate === UpdateState.SCHEDULED}
				<Button class="cursor-pointer" size="sm" disabled={busy} onclick={update}>
					{busy ? 'Updating...' : 'Update now'}
				</Button>
			{:else if ustate === UpdateState.NEEDS_APPROVAL}
				<Button class="cursor-pointer" size="sm" disabled={busy} onclick={update}>
					{busy ? 'Updating...' : 'Approve and update'}
				</Button>
				<Button class="cursor-pointer" variant="outline" size="sm" disabled={busy} onclick={dismiss}>Dismiss</Button>
			{:else if ustate === UpdateState.ROLLED_BACK && u?.availableVersion}
				<Button class="cursor-pointer" variant="outline" size="sm" disabled={busy} onclick={update}>
					{busy ? 'Updating...' : needsApproval ? 'Approve and try again' : 'Try again'}
				</Button>
			{/if}
			{#if u?.canRollback}
				<Button
					class="cursor-pointer"
					variant="outline"
					size="sm"
					disabled={busy || updating}
					onclick={() => (rollingBack = true)}
				>
					Roll back to {u.previousVersion}
				</Button>
			{/if}
		</div>
	{/if}

	<Field.Field orientation="horizontal">
		<Field.Content>
			<Field.Label for="auto-update-{autoId}">Automatic updates</Field.Label>
			<Field.Description>
				Applies updates that need no new permissions in the <a
					href="/settings/system#window"
					class="underline underline-offset-2">update window</a
				>. Updates that need approval always wait for an admin.
			</Field.Description>
		</Field.Content>
		<Switch
			id="auto-update-{autoId}"
			bind:checked={autoOn}
			disabled={!canEdit || updating || savingAuto}
			onCheckedChange={(v) => setAuto(v)}
		/>
	</Field.Field>
</div>

{#if rollingBack}
	<RollbackDialog {client} onClose={() => (rollingBack = false)} />
{/if}
