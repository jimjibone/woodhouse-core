<script lang="ts">
	import type { DevicePermission } from '$lib/api/v2/clients/install_service_pb';
	import * as Field from '$lib/components/ui/field';
	import Input from '$lib/components/ui/input/input.svelte';

	let {
		devices,
		paths = $bindable(),
		showErrors = false
	}: { devices: DevicePermission[]; paths: string[]; showErrors?: boolean } = $props();

	const id = $props.id();
</script>

<Field.Group>
	{#each devices as dev, i (i)}
		<Field.Field>
			<Field.Label for="devpath-{id}-{i}">{dev.description || dev.kind} ({dev.kind})</Field.Label>
			<Input
				id="devpath-{id}-{i}"
				type="text"
				placeholder="/dev/ttyUSB0"
				autocomplete="off"
				bind:value={paths[i]}
				aria-invalid={showErrors && !paths[i]?.trim()}
			/>
			<Field.Description>Path of the device on the host running core.</Field.Description>
			{#if showErrors && !paths[i]?.trim()}
				<Field.Error>A path is required.</Field.Error>
			{/if}
		</Field.Field>
	{/each}
</Field.Group>
