<script lang="ts">
	import { UpdateState, type InstalledClient } from '$lib/api/v2/clients/install_service_pb';
	import { Badge } from '$lib/components/ui/badge';
	import { cn } from '$lib/utils';

	let { client }: { client: InstalledClient } = $props();

	const u = $derived(client.update);

	const view = $derived.by(
		(): { label: string; variant: 'default' | 'secondary' | 'destructive' | 'outline'; cls: string } | undefined => {
			if (!u) return undefined;
			if (u.state === UpdateState.UPDATING) {
				return { label: 'Updating', variant: 'outline', cls: 'border-sky-500/60 text-sky-700 dark:text-sky-400' };
			}
			if (u.installedRevoked) return { label: 'Version withdrawn', variant: 'destructive', cls: '' };
			const amber = 'border-amber-500/60 text-amber-700 dark:text-amber-400';
			switch (u.state) {
				case UpdateState.AVAILABLE:
				case UpdateState.SCHEDULED:
					return {
						label: `Update ${u.availableVersion}`,
						variant: 'outline',
						cls: 'border-sky-500/60 text-sky-700 dark:text-sky-400'
					};
				case UpdateState.NEEDS_APPROVAL:
					return { label: 'Needs approval', variant: 'outline', cls: amber };
				case UpdateState.BLOCKED:
					return { label: 'Update blocked', variant: 'secondary', cls: '' };
				case UpdateState.ROLLED_BACK:
					return { label: 'Rolled back', variant: 'outline', cls: amber };
				case UpdateState.FAILED:
					return { label: 'Update failed', variant: 'destructive', cls: '' };
			}
			return undefined;
		}
	);
</script>

{#if view}
	<Badge variant={view.variant} class={cn(view.cls)} data-testid="update-badge">{view.label}</Badge>
{/if}
