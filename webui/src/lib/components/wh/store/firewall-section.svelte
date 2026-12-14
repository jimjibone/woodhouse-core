<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import {
		FirewallMode,
		type GetFirewallResponse,
		type InstalledClient
	} from '$lib/api/v2/clients/install_service_pb';
	import * as Tabs from '$lib/components/ui/tabs';
	import { InstallServiceClient, errorMessage } from '$lib/stores/install-client';
	import { exampleSubnet, firewallCommands, firewallTools, ruleName } from './firewall-commands';

	// What the client's ports need from the host firewall. On woodhouse-os the
	// agent applies the rules; elsewhere the reader does.
	let { client }: { client: InstalledClient } = $props();

	let fw = $state<GetFirewallResponse | undefined>(undefined);
	let loadError = $state('');
	let tool = $state('nftables');

	const rules = $derived((fw?.rules ?? []).filter((r) => r.clientId === client.clientId));

	const load = async () => {
		try {
			fw = await InstallServiceClient.getFirewall({});
			loadError = '';
		} catch (e) {
			loadError = errorMessage(e);
		}
	};
	let timer: ReturnType<typeof setInterval> | undefined;
	onMount(() => {
		load();
		// The agent may not have applied a new set yet.
		timer = setInterval(load, 5000);
	});
	onDestroy(() => clearInterval(timer));
</script>

<div class="grid gap-3 text-sm" data-testid="firewall-section">
	{#if loadError}
		<p class="text-destructive break-words">Could not read the firewall rules: {loadError}</p>
	{:else if !fw}
		<p class="text-muted-foreground">Loading...</p>
	{:else if fw.mode === FirewallMode.OS_MANAGED}
		<p data-testid="firewall-os">
			The operating system manages these rules. They are open to the local network only, and only while this client is
			installed.
		</p>
		<ul class="grid gap-1">
			{#each rules as r (r.protocol + r.port)}
				<li><span class="font-mono">{ruleName(r)}</span> <span class="text-muted-foreground">{r.description}</span></li>
			{/each}
		</ul>
		{#if fw.lastError}
			<p class="text-amber-700 dark:text-amber-400 break-words" data-testid="firewall-error">
				Not applied: {fw.lastError}
			</p>
		{:else if fw.applied}
			<p class="text-green-700 dark:text-green-400" data-testid="firewall-applied">Applied.</p>
		{:else}
			<p class="text-muted-foreground" data-testid="firewall-pending">Waiting for the system to apply them.</p>
		{/if}
	{:else}
		<p data-testid="firewall-manual">
			Core cannot change this host's firewall. Open these ports to the local network yourself, or the client will not work:
		</p>
		<ul class="grid gap-1">
			{#each rules as r (r.protocol + r.port)}
				<li><span class="font-mono">{ruleName(r)}</span> <span class="text-muted-foreground">{r.description}</span></li>
			{/each}
		</ul>
		<Tabs.Root bind:value={tool}>
			<Tabs.List>
				{#each firewallTools as t (t.id)}
					<Tabs.Trigger value={t.id}>{t.label}</Tabs.Trigger>
				{/each}
			</Tabs.List>
			{#each firewallTools as t (t.id)}
				<Tabs.Content value={t.id}>
					<pre
						class="overflow-x-auto rounded-md bg-muted p-3 font-mono text-xs"
						data-testid="firewall-commands-{t.id}">{firewallCommands(t.id, rules)}</pre>
				</Tabs.Content>
			{/each}
		</Tabs.Root>
		<p class="text-xs text-muted-foreground">
			Examples: replace <span class="font-mono">{exampleSubnet}</span> with the subnet of your local network, and adjust the
			table, chain or zone to your setup.
		</p>
	{/if}
</div>
