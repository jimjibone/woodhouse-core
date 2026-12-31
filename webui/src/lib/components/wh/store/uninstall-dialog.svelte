<script lang="ts">
	import { onDestroy } from 'svelte';
	import { toast } from 'svelte-sonner';
	import { DataOnUninstall, type InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Field from '$lib/components/ui/field';
	import Dialog from '$lib/components/wh/ui/dialog.svelte';
	import { DevicesStore } from '$lib/stores/devices-stream';
	import { InstallServiceClient, errorMessage } from '$lib/stores/install-client';

	let { client, onClose, onUninstalled }: { client: InstalledClient; onClose: () => void; onUninstalled: () => void } =
		$props();

	let open = $state(true);
	$effect(() => {
		if (!open) onClose();
	});

	let busy = $state(false);
	let error = $state('');
	let deviceNames = $state<string[]>([]);

	const wid = $derived(client.woodhouseClientId || client.clientId);
	onDestroy(
		DevicesStore.subscribe((u) => {
			deviceNames = u.devices.filter((d) => d.clientID === wid).map((d) => d.name ?? d.id);
		})
	);

	const label = $derived(client.name || client.clientId);

	const run = async (data: DataOnUninstall) => {
		// The client can leave the installed list before the call returns, which
		// unmounts this dialog and leaves the client prop undefined.
		const name = label;
		const done = onUninstalled;
		busy = true;
		error = '';
		try {
			await InstallServiceClient.uninstall({ clientId: client.clientId, data });
			toast.success(
				data === DataOnUninstall.DELETE
					? `${name} uninstalled and its data deleted`
					: `${name} uninstalled, data kept`
			);
			open = false;
			done();
		} catch (err) {
			error = errorMessage(err);
		} finally {
			busy = false;
		}
	};
</script>

<Dialog title={`Uninstall ${label}`} bind:open>
	<div class="grid gap-4">
		<p class="text-sm text-muted-foreground">
			The client stops and its container is removed. Choose what happens to its data.
		</p>

		<div class="grid gap-3">
			<div class="grid gap-1 rounded-lg border p-3">
				<div class="text-sm font-semibold">Keep data</div>
				<p class="text-sm text-muted-foreground">
					Keeps the data volume, the client record, its pairing and its devices. Installing {label} again picks them up and
					it reconnects as before.
				</p>
				<div>
					<Button
						class="mt-1 cursor-pointer"
						variant="outline"
						disabled={busy}
						onclick={() => run(DataOnUninstall.KEEP)}
					>
						Uninstall and keep data
					</Button>
				</div>
			</div>

			<div class="grid gap-1 rounded-lg border border-destructive/40 p-3">
				<div class="text-sm font-semibold text-destructive">Delete data</div>
				<p class="text-sm text-muted-foreground">
					Also removes the data volume, revokes the client's credentials and deletes the client record and its devices
					{#if deviceNames.length === 0}
						(none are known at the moment).
					{:else}
						({deviceNames.length}
						{deviceNames.length === 1 ? 'device' : 'devices'}: {deviceNames.slice(0, 5).join(', ')}{deviceNames.length >
						5
							? `, and ${deviceNames.length - 5} more`
							: ''}).
					{/if}
					<strong>This cannot be undone.</strong>
				</p>
				<div>
					<Button
						class="mt-1 cursor-pointer"
						variant="destructive"
						disabled={busy}
						onclick={() => run(DataOnUninstall.DELETE)}
					>
						Uninstall and delete data
					</Button>
				</div>
			</div>
		</div>

		{#if error}<Field.Error>{error}</Field.Error>{/if}

		{#if busy}
			<p class="text-sm text-muted-foreground">
				Uninstalling. Stopping the client can take a few seconds; it carries on if this page is closed.
			</p>
		{/if}

		<div class="flex justify-end">
			<Button class="cursor-pointer" variant="ghost" disabled={busy} onclick={() => (open = false)}>Cancel</Button>
		</div>
	</div>
</Dialog>
