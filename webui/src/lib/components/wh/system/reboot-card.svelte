<script lang="ts">
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Card from '$lib/components/ui/card';
	import type { SystemModel } from '$lib/system/system-model.svelte';
	import { isBusy } from '$lib/system/update-state';
	import ConfirmDialog from './confirm-dialog.svelte';

	let { model }: { model: SystemModel } = $props();

	const s = $derived(model.status);
	const waiting = $derived(s?.installedVersion ?? '');
	const following = $derived(model.watch !== undefined && model.watch.outcome === undefined);
	let confirming = $state(false);
</script>

<Card.Root data-testid="reboot-card">
	<Card.Header>
		<Card.Title class="text-base">Reboot</Card.Title>
		<Card.Description>
			{#if waiting}
				Version {waiting} is installed and starts with the next reboot.
			{:else}
				Restart the device. Woodhouse is unavailable for a few minutes.
			{/if}
		</Card.Description>
	</Card.Header>
	<Card.Content class="grid gap-2">
		<div>
			<Button
				class="cursor-pointer"
				variant="outline"
				disabled={!s || model.busy !== '' || following || model.unreachable || (s !== undefined && isBusy(s.phase))}
				onclick={() => {
					model.actionError = '';
					confirming = true;
				}}
			>
				Reboot
			</Button>
		</div>
	</Card.Content>
</Card.Root>

{#if confirming}
	<ConfirmDialog
		title="Reboot the device"
		confirmLabel="Reboot"
		busyLabel="Rebooting..."
		busy={model.busy === 'reboot'}
		error={model.actionError}
		onConfirm={() => model.reboot()}
		onClose={() => (confirming = false)}
	>
		<p><strong>Woodhouse will be unavailable for a few minutes.</strong></p>
		{#if waiting}
			<p>
				Version {waiting} is installed and starts with this reboot. If it fails, the device goes back to the old version.
			</p>
		{/if}
	</ConfirmDialog>
{/if}
