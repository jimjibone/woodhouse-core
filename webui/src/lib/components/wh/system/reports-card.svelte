<script lang="ts">
	import ChevronRightIcon from '@lucide/svelte/icons/chevron-right';
	import * as Card from '$lib/components/ui/card';
	import * as Collapsible from '$lib/components/ui/collapsible';
	import { Skeleton } from '$lib/components/ui/skeleton';
	import { cn } from '$lib/utils';
	import type { SystemModel } from '$lib/system/system-model.svelte';
	import { reportTime, stageText } from '$lib/system/info';

	let { model }: { model: SystemModel } = $props();

	// The device keeps these oldest first; the newest is the one to read.
	const reports = $derived([...(model.reports ?? [])].reverse());
	let openIndex = $state(-1);
</script>

<Card.Root data-testid="reports-card">
	<Card.Header>
		<Card.Title class="text-base">Failed updates</Card.Title>
		<Card.Description
			>Updates that did not work. The device went back to the previous version each time.</Card.Description
		>
	</Card.Header>
	<Card.Content>
		{#if !model.reports}
			{#if model.detailError}
				<p class="text-sm text-destructive break-words">Could not read this: {model.detailError}</p>
			{:else}
				<Skeleton class="h-12 w-full" />
			{/if}
		{:else if reports.length === 0}
			<p class="text-sm text-muted-foreground">No failed updates.</p>
		{:else}
			<ul class="grid gap-3">
				{#each reports as r, i (r.time + r.version)}
					<li>
						<Collapsible.Root open={openIndex === i} onOpenChange={(v) => (openIndex = v ? i : -1)}>
							<Collapsible.Trigger
								class="flex w-full cursor-pointer items-start gap-1.5 text-left text-sm font-medium transition-colors select-none hover:text-foreground"
							>
								<ChevronRightIcon
									class={cn('mt-0.5 size-4 shrink-0 transition-transform duration-200', openIndex === i && 'rotate-90')}
								/>
								<span class="grid gap-0.5">
									<span class="break-all">Version {r.version || 'unknown'}: {stageText(r.stage)}</span>
									<span class="text-xs font-normal text-muted-foreground">{reportTime(r)}</span>
								</span>
							</Collapsible.Trigger>
							<Collapsible.Content class="grid gap-2 pt-2 pl-5.5 text-sm">
								{#if r.reason}<p class="break-words">{r.reason}</p>{/if}
								{#if r.previousVersion}
									<p class="text-muted-foreground">Went back to version {r.previousVersion}.</p>
								{/if}
								{#if r.log.length > 0}
									<!-- A scrollable log must be reachable by keyboard. -->
									<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
									<pre
										class="max-h-64 overflow-auto rounded-md border bg-muted/40 p-2 font-mono text-xs whitespace-pre-wrap break-words"
										tabindex="0"
										aria-label="Log">{r.log.join('\n')}</pre>
								{:else}
									<p class="text-muted-foreground">No log.</p>
								{/if}
							</Collapsible.Content>
						</Collapsible.Root>
					</li>
				{/each}
			</ul>
		{/if}
	</Card.Content>
</Card.Root>
