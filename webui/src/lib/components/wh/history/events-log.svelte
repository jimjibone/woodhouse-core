<script lang="ts">
	// Recorded events for a selector, newest first, with "load more" paging.
	import { untrack } from 'svelte';
	import type { HistoryEvent, HistorySelector } from '$lib/api/v2/clients/history_service_pb';
	import type { DevicesStoreDevice } from '$lib/stores/devices-stream';
	import { HistoryServiceClient, errorMessage, isAborted } from '$lib/stores/history-client';
	import { formatValue } from '$lib/device';
	import { targetName } from '$lib/history/names';
	import { toHeadlineCase } from '$lib/tools/headline-case';
	import Button from '$lib/components/ui/button/button.svelte';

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
		/** Bumped by live refresh: reload the first page for new events. */
		tick?: number;
	} = $props();

	let events = $state.raw<HistoryEvent[]>([]);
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
			const res = await HistoryServiceClient.queryEvents(
				{ selector, startMs: BigInt(startMs), endMs: BigInt(endMs), limit: pageSize, pageToken: token },
				{ signal: c.signal }
			);
			events = reset ? res.events : [...events, ...res.events];
			nextToken = res.nextPageToken;
			loaded = true;
		} catch (err) {
			if (isAborted(err)) return;
			error = errorMessage(err);
		} finally {
			if (ctl === c) loading = false;
		}
	}

	// Reload from the top when the selector or range changes.
	$effect(() => {
		void selector;
		void startMs;
		void endMs;
		untrack(() => {
			events = [];
			nextToken = '';
			loaded = false;
			fetchPage('', true);
		});
		return () => ctl?.abort();
	});

	// Live refresh: pick up new events at the top, but leave the list alone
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
			if (loaded && !loading && events.length <= pageSize) fetchPage('', true);
		});
	});
</script>

<div class="rounded-xl border bg-card/50 shadow-sm">
	{#if error}
		<p class="p-4 text-sm text-destructive">{error}</p>
	{:else if !loaded}
		<p class="p-4 text-sm text-muted-foreground">Loading...</p>
	{:else if events.length === 0}
		<p class="p-4 text-sm text-muted-foreground">No events in this range.</p>
	{:else}
		<ul class="divide-y">
			{#each events as ev, i (`${ev.tsMs}:${ev.deviceId}:${ev.endpointId}:${ev.serviceId}:${ev.eventId}:${i}`)}
				<li class="grid grid-cols-[1fr_auto] gap-x-3 gap-y-0.5 px-4 py-2 text-sm">
					<div class="min-w-0">
						<span class="font-medium">{toHeadlineCase(ev.eventId)}</span>
						<span class="break-words text-muted-foreground">
							{targetName(devices, ev.deviceId, ev.endpointId, ev.serviceId, showDevice)}
						</span>
					</div>
					<time class="text-xs text-muted-foreground">{new Date(Number(ev.tsMs)).toLocaleString()}</time>
					{#if ev.fields.length > 0}
						<div class="col-span-2 grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5 text-xs">
							{#each ev.fields as f (f.id)}
								<span class="text-muted-foreground">{toHeadlineCase(f.id)}</span>
								<span class="break-words">{formatValue(f.value)}</span>
							{/each}
						</div>
					{/if}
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
