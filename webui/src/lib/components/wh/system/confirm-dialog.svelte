<script lang="ts">
	import type { Snippet } from 'svelte';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Field from '$lib/components/ui/field';
	import Dialog from '$lib/components/wh/ui/dialog.svelte';

	// A confirm step for an action that takes the house's Woodhouse offline.
	// onConfirm returns true when the action started, which closes the dialog;
	// otherwise the dialog stays and shows the error.
	let {
		title,
		confirmLabel,
		busyLabel,
		busy,
		error = '',
		onConfirm,
		onClose,
		children
	}: {
		title: string;
		confirmLabel: string;
		busyLabel: string;
		busy: boolean;
		error?: string;
		onConfirm: () => Promise<boolean>;
		onClose: () => void;
		children: Snippet;
	} = $props();

	let open = $state(true);
	$effect(() => {
		if (!open) onClose();
	});

	const run = async () => {
		if (await onConfirm()) open = false;
	};
</script>

<Dialog {title} bind:open>
	<div class="grid gap-4">
		<div class="grid gap-2 text-sm">{@render children()}</div>
		{#if error}<Field.Error>{error}</Field.Error>{/if}
		<div class="flex justify-end gap-2">
			<Button class="cursor-pointer" variant="outline" disabled={busy} onclick={() => (open = false)}>Cancel</Button>
			<Button class="cursor-pointer" variant="destructive" disabled={busy} onclick={run}>
				{busy ? busyLabel : confirmLabel}
			</Button>
		</div>
	</div>
</Dialog>
