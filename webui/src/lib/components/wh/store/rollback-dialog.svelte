<script lang="ts">
	import { toast } from 'svelte-sonner';
	import type { InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Field from '$lib/components/ui/field';
	import Dialog from '$lib/components/wh/ui/dialog.svelte';
	import { InstallServiceClient, errorMessage } from '$lib/stores/install-client';
	import { formatTime } from './format';

	let { client, onClose }: { client: InstalledClient; onClose: () => void } = $props();

	let open = $state(true);
	$effect(() => {
		if (!open) onClose();
	});

	let busy = $state(false);
	let error = $state('');

	const label = $derived(client.name || client.clientId);
	const previous = $derived(client.update?.previousVersion ?? '');
	const snapshotAt = $derived(client.update?.snapshotAtMs ?? 0n);

	const run = async () => {
		busy = true;
		error = '';
		try {
			await InstallServiceClient.rollback({ clientId: client.clientId });
			toast.success(`${label} rolled back to ${previous}`);
			open = false;
		} catch (err) {
			error = errorMessage(err);
		} finally {
			busy = false;
		}
	};
</script>

<Dialog title={`Roll back ${label}`} bind:open>
	<div class="grid gap-4">
		<p class="text-sm text-muted-foreground">
			Restores version {previous} together with the settings and data it had before the update.
		</p>
		<p class="text-sm">
			<strong>Changes made since the update are lost.</strong>
			The data snapshot was taken {formatTime(snapshotAt)}; anything the client stored after that is discarded.
		</p>
		{#if error}<Field.Error>{error}</Field.Error>{/if}
		{#if busy}
			<p class="text-sm text-muted-foreground">Rolling back. This can take a minute; it carries on if this page is closed.</p>
		{/if}
		<div class="flex justify-end gap-2">
			<Button class="cursor-pointer" variant="outline" disabled={busy} onclick={() => (open = false)}>Cancel</Button>
			<Button class="cursor-pointer" variant="destructive" disabled={busy} onclick={run}>
				{busy ? 'Rolling back...' : `Roll back to ${previous}`}
			</Button>
		</div>
	</div>
</Dialog>
