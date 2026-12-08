<script lang="ts">
	// Recorded actions (writes and commands) for a selector, newest first,
	// with "load more" paging.
	import { untrack } from 'svelte';
	import { ActionResponse_ActionStatus as Status } from '$lib/api/v2/clients/client_service_pb';
	import type { HistoryAction, HistorySelector } from '$lib/api/v2/clients/history_service_pb';
	import type { DevicesStoreDevice } from '$lib/stores/devices-stream';
	import { HistoryServiceClient, errorMessage, isAborted } from '$lib/stores/history-client';
	import { formatValue } from '$lib/device';
	import { targetName } from '$lib/history/names';
	import { toHeadlineCase } from '$lib/tools/headline-case';
	import Button from '$lib/components/ui/button/button.svelte';
	import { cn } from '$lib/utils';

	let {
		selector,
		startMs,
		endMs = 0,
		devices,
		showDevice = true,
		pageSize = 25,
		tick = 0
	}: {
		selector: HistorySelector;
		startMs: number;
		/** Zero means now. */
		endMs?: number;
		devices: readonly DevicesStoreDevice[];
		showDevice?: boolean;
		pageSize?: number;
		/** Bumped by live refresh: reload the first page for new actions. */
		tick?: number;
	} = $props();

	let actions = $state.raw<HistoryAction[]>([]);
	let nextToken = $state('');
	let loading = $state(false);
	let loaded = $state(false);
	let error = $state<string | null>(null);
	let ctl: AbortController | undefined;

	async function fetchPage(token: string, reset: boolean) {
		ctl?.abort();
		const c = (ctl = new AbortController());
		loading = true;
		error = null;
		try {
			const res = await HistoryServiceClient.queryActions(
				{ selector, startMs: BigInt(startMs), endMs: BigInt(endMs), limit: pageSize, pageToken: token },
				{ signal: c.signal }
			);
			actions = reset ? res.actions : [...actions, ...res.actions];
			nextToken = res.nextPageToken;
			loaded = true;
		} catch (err) {
			if (isAborted(err)) return;
			error = errorMessage(err);
		} finally {
			if (ctl === c) loading = false;
		}
	}

	$effect(() => {
		void selector;
		void startMs;
		void endMs;
		untrack(() => {
			actions = [];
			nextToken = '';
			loaded = false;
			fetchPage('', true);
		});
		return () => ctl?.abort();
	});

	// Live refresh: pick up new actions at the top, but leave the list alone
	// once the user has loaded more pages (it would collapse under them).
	let seenTick: number | undefined;
	$effect(() => {
		const t = tick;
		if (seenTick === undefined || t === seenTick) {
			seenTick = t;
			return;
		}
		seenTick = t;
		untrack(() => {
			if (loaded && !loading && actions.length <= pageSize) fetchPage('', true);
		});
	});

	const statusName = (s: Status): string => (s === Status.UNDEFINED ? 'Pending' : toHeadlineCase(Status[s] ?? 'unknown'));
	const statusClass = (s: Status): string => {
		if (s === Status.COMPLETE) return 'text-green-600';
		if (s === Status.UNDEFINED || s === Status.QUEUED || s === Status.SENT) return 'text-muted-foreground';
		return 'text-destructive';
	};

	// "Set a = 1, b = 2" for writes, "name(a = 1)" for commands.
	const describe = (a: HistoryAction): string => {
		const fields = (fs: { id: string; value?: Parameters<typeof formatValue>[0] }[]) =>
			fs.map((f) => `${f.id} = ${formatValue(f.value)}`).join(', ');
		switch (a.action.case) {
			case 'write':
				return `Set ${fields(a.action.value.values)}`;
			case 'command':
				return `${a.action.value.id}(${fields(a.action.value.params)})`;
		}
		return '';
	};

	const origin = (a: HistoryAction): string => a.originName || a.origin;
</script>

<div class="rounded-xl border bg-card/50 shadow-sm">
	{#if error}
		<p class="p-4 text-sm text-destructive">{error}</p>
	{:else if !loaded}
		<p class="p-4 text-sm text-muted-foreground">Loading...</p>
	{:else if actions.length === 0}
		<p class="p-4 text-sm text-muted-foreground">No actions in this range.</p>
	{:else}
		<ul class="divide-y">
			{#each actions as a (a.actionId || `${a.tsMs}:${a.deviceId}:${a.serviceId}`)}
				<li class="grid grid-cols-[1fr_auto] gap-x-3 gap-y-0.5 px-4 py-2 text-sm">
					<div class="min-w-0">
						<span class="break-words font-medium">{describe(a)}</span>
						<span class="break-words text-muted-foreground">
							{targetName(devices, a.deviceId, a.endpointId, a.serviceId, showDevice)}
						</span>
					</div>
					<time class="text-xs text-muted-foreground">{new Date(Number(a.tsMs)).toLocaleString()}</time>
					<div class="col-span-2 flex flex-wrap items-baseline gap-x-3 text-xs">
						<span class="text-muted-foreground">{origin(a)}</span>
						<span class={cn('font-medium', statusClass(a.status))}>{statusName(a.status)}</span>
						{#if a.details}<span class="break-words text-muted-foreground">{a.details}</span>{/if}
					</div>
				</li>
			{/each}
		</ul>
	{/if}
	{#if loaded && nextToken}
		<div class="border-t p-2 text-center">
			<Button variant="ghost" size="sm" class="cursor-pointer" disabled={loading} onclick={() => fetchPage(nextToken, false)}>
				{loading ? 'Loading...' : 'Load more'}
			</Button>
		</div>
	{/if}
</div>
