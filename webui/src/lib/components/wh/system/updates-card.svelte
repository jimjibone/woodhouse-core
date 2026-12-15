<script lang="ts">
	import CircleCheckIcon from '@lucide/svelte/icons/circle-check';
	import LoaderIcon from '@lucide/svelte/icons/loader-circle';
	import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert';
	import * as Alert from '$lib/components/ui/alert';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Card from '$lib/components/ui/card';
	import * as Field from '$lib/components/ui/field';
	import { Progress } from '$lib/components/ui/progress';
	import { Skeleton } from '$lib/components/ui/skeleton';
	import { Switch } from '$lib/components/ui/switch';
	import { formatTime } from '$lib/components/wh/store/format';
	import { clock } from '$lib/stores/clock';
	import { onDestroy } from 'svelte';
	import type { SystemModel } from '$lib/system/system-model.svelte';
	import {
		canInstall,
		isBusy,
		outageIsLong,
		outcomeMessage,
		pendingVersion,
		showsProgress,
		stageMessage,
		stateLine
	} from '$lib/system/update-state';
	import ConfirmDialog from './confirm-dialog.svelte';

	let { model }: { model: SystemModel } = $props();

	const autoId = $props.id();

	let now = $state(Date.now());
	onDestroy(clock.subscribe((v) => (now = v)));

	const s = $derived(model.status);
	const w = $derived(model.watch);
	const following = $derived(w !== undefined && w.outcome === undefined);
	const message = $derived(w && !w.outcome ? stageMessage(w, outageIsLong(w, now)) : undefined);
	const outcome = $derived(w?.outcome ? outcomeMessage(w.outcome, model.rollbackReason) : undefined);
	const version = $derived(s ? pendingVersion(s) : '');
	const progress = $derived(s && s.progressPercent > 0 ? s.progressPercent : null);
	const nextInstall = $derived(s ? Number(s.nextInstallMs) : 0);

	let confirming = $state(false);
</script>

<Card.Root id="updates" data-testid="updates-card">
	<Card.Header>
		<Card.Title class="text-base">Updates</Card.Title>
		<Card.Description>Updates to the Woodhouse software on this device.</Card.Description>
	</Card.Header>
	<Card.Content class="grid gap-4">
		{#if !s}
			{#if model.statusError}
				<Alert.Root variant="destructive" data-testid="updates-error">
					<TriangleAlertIcon />
					<Alert.Title>Could not read the update status</Alert.Title>
					<Alert.Description>
						<span class="break-words">{model.statusError}</span>
						<Button class="cursor-pointer" variant="outline" size="sm" onclick={() => model.refresh()}>Retry</Button>
					</Alert.Description>
				</Alert.Root>
			{:else}
				<Skeleton class="h-24 w-full" />
			{/if}
		{:else}
			{#if model.unreachable && !following}
				<Alert.Root variant="warning" data-testid="updates-unreachable">
					<TriangleAlertIcon />
					<Alert.Title>Cannot reach Woodhouse</Alert.Title>
					<Alert.Description>
						<span class="break-words">{model.statusError}</span>
						The numbers below may be out of date. Trying again.
					</Alert.Description>
				</Alert.Root>
			{/if}

			<dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
				<dt class="text-muted-foreground">Version</dt>
				<dd data-testid="current-version">{s.currentVersion || 'Unknown'}</dd>
				<dt class="text-muted-foreground">Channel</dt>
				<dd>{s.channel || 'Unknown'}</dd>
				<dt class="text-muted-foreground">Last checked</dt>
				<dd>{formatTime(s.lastCheckMs)}</dd>
			</dl>

			{#if message}
				<Alert.Root data-testid="updates-watch">
					<LoaderIcon class="animate-spin" />
					<Alert.Title>{message.title}</Alert.Title>
					{#if message.detail}
						<Alert.Description>{message.detail}</Alert.Description>
					{/if}
				</Alert.Root>
			{:else if outcome && w}
				<Alert.Root variant={outcome.tone === 'error' ? 'destructive' : 'default'} data-testid="updates-outcome">
					{#if outcome.tone === 'error'}<TriangleAlertIcon />{:else}<CircleCheckIcon />{/if}
					<Alert.Title>{outcome.title}</Alert.Title>
					<Alert.Description>
						{#if outcome.detail}<span class="break-words">{outcome.detail}</span>{/if}
						{#if model.reloadOffered}
							<span>The web interface may have been updated too. Reload this page to use the new one.</span>
						{/if}
						<span class="flex flex-wrap gap-2 pt-1">
							{#if model.reloadOffered}
								<Button class="cursor-pointer" size="sm" onclick={() => location.reload()}>Reload</Button>
							{/if}
							<Button class="cursor-pointer" variant="outline" size="sm" onclick={() => model.dismissWatch()}>
								Dismiss
							</Button>
						</span>
					</Alert.Description>
				</Alert.Root>
			{/if}

			{#if !following}
				<div class="grid gap-1 text-sm" data-testid="updates-state">
					<p>{stateLine(s)}</p>
					{#if !isBusy(s.phase) && s.lastResult && (s.availableVersion || s.installedVersion)}
						<p class="text-muted-foreground">{s.lastResult}</p>
					{/if}
				</div>

				{#if showsProgress(s.phase)}
					<div class="grid gap-1">
						<Progress value={progress} aria-label="Update progress" />
						{#if progress !== null}
							<span class="text-xs text-muted-foreground">{progress}%</span>
						{/if}
					</div>
				{/if}

				{#if s.developmentBuild}
					<p class="text-sm text-muted-foreground" data-testid="updates-dev">
						This is a development build. It does not update.
					</p>
				{:else}
					{#if s.lastError}
						<Alert.Root variant="destructive" data-testid="updates-last-error">
							<TriangleAlertIcon />
							<Alert.Title>The last update run failed</Alert.Title>
							<Alert.Description><span class="break-words">{s.lastError}</span></Alert.Description>
						</Alert.Root>
					{/if}

					{#if nextInstall > 0 && version && s.auto}
						<p class="text-sm" data-testid="updates-next">
							Will install {formatTime(nextInstall)}, in the
							<a href="#window" class="underline underline-offset-2">update window</a>.
						</p>
					{/if}
					{#if s.holdClients}
						<p class="text-sm text-muted-foreground">Client updates wait until this device update is done.</p>
					{/if}
				{/if}
			{/if}

			{#if model.actionError}
				<Field.Error data-testid="updates-action-error">{model.actionError}</Field.Error>
			{/if}

			{#if !s.developmentBuild && !following}
				<div class="flex flex-wrap items-center gap-2">
					<Button
						class="cursor-pointer"
						variant="outline"
						size="sm"
						disabled={model.busy !== '' || isBusy(s.phase)}
						onclick={() => model.check()}
					>
						{model.busy === 'check' ? 'Checking...' : 'Check now'}
					</Button>
					{#if canInstall(s)}
						<Button
							class="cursor-pointer"
							size="sm"
							disabled={model.busy !== '' || model.unreachable}
							onclick={() => {
								model.actionError = '';
								confirming = true;
							}}
						>
							Install and reboot
						</Button>
					{/if}
				</div>

				<Field.Field orientation="horizontal">
					<Field.Content>
						<Field.Label for="auto-{autoId}">Automatic updates</Field.Label>
						<Field.Description>
							Download new versions and install them in the <a href="#window" class="underline underline-offset-2"
								>update window</a
							>. The device then reboots.
						</Field.Description>
					</Field.Content>
					<Switch
						id="auto-{autoId}"
						bind:checked={() => s.auto, (v) => model.setAuto(v)}
						disabled={model.busy !== '' || model.unreachable}
					/>
				</Field.Field>
			{/if}
		{/if}
	</Card.Content>
</Card.Root>

{#if confirming && s}
	<ConfirmDialog
		title="Install and reboot"
		confirmLabel="Install and reboot"
		busyLabel="Starting..."
		busy={model.busy === 'install'}
		error={model.actionError}
		onConfirm={() => model.install()}
		onClose={() => (confirming = false)}
	>
		<p>
			{#if s.installedVersion && !s.availableVersion}
				Version {s.installedVersion} is installed. The device reboots to start it.
			{:else}
				Version {version} is installed on the device, then the device reboots into it.
			{/if}
		</p>
		<p>
			<strong>Woodhouse will be unavailable for a few minutes.</strong>
			If the new version fails, the device goes back to the old version ({s.currentVersion}).
		</p>
	</ConfirmDialog>
{/if}
