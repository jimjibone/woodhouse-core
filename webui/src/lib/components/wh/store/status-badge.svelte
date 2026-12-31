<script lang="ts">
	import { ContainerStatus, type ContainerState } from '$lib/api/v2/clients/install_service_pb';
	import { Badge } from '$lib/components/ui/badge';
	import { cn } from '$lib/utils';
	import { statusView } from './status';

	let { state, desiredRunning }: { state: ContainerState | undefined; desiredRunning: boolean } = $props();

	const view = $derived(statusView(state?.status ?? ContainerStatus.UNSPECIFIED, desiredRunning));
</script>

<Badge variant={view.variant} class={cn(view.cls)}>{view.label}</Badge>
