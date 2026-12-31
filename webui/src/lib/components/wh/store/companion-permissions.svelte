<script lang="ts">
	import type { Companion } from '$lib/api/v2/clients/install_service_pb';
	import { companionName, settingTitle } from './companions';
	import PermissionsList from './permissions-list.svelte';

	let {
		companions,
		// The client's schema, for the setting's title.
		schemaJson
	}: { companions: Companion[]; schemaJson: string | undefined } = $props();
</script>

<div class="grid gap-3">
	{#each companions as c (c.id)}
		<div class="grid gap-2 rounded-lg border p-3" data-testid="companion-permissions">
			<div class="grid gap-1">
				<h4 class="text-sm font-semibold">{companionName(c)}</h4>
				<p class="text-sm text-muted-foreground">
					A separate helper container.
					{c.enabledWhenKey
						? `Only when ${settingTitle(schemaJson, c.enabledWhenKey)} is ${c.enabledWhenValue}.`
						: 'It always runs.'}
				</p>
			</div>
			<PermissionsList permissions={c.permissions} companion />
		</div>
	{/each}
</div>
