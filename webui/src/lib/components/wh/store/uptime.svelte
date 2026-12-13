<script lang="ts">
	import { onDestroy } from 'svelte';
	import { ContainerStatus, type InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import { clock } from '$lib/stores/clock';
	import { formatDuration, formatTime } from './format';

	let { client }: { client: InstalledClient } = $props();

	let now = $state(Date.now());
	onDestroy(clock.subscribe((v) => (now = v)));

	const cs = $derived(client.state);
	const text = $derived.by(() => {
		if (!cs) return '';
		switch (cs.status) {
			case ContainerStatus.RUNNING:
				return cs.startedAtMs > 0n ? `Up ${formatDuration(now - Number(cs.startedAtMs))}` : 'Running';
			case ContainerStatus.EXITED:
				return cs.finishedAtMs > 0n
					? `Exited with code ${cs.exitCode} at ${formatTime(cs.finishedAtMs)}`
					: `Exited with code ${cs.exitCode}`;
		}
		return '';
	});
</script>

{#if text}<span>{text}</span>{/if}
