<script lang="ts">
	// A complete history view for a selector (one device, or a zone): lists
	// the recorded series, plans charts for them, queries them over the chosen
	// range, and shows the events and actions logs. Renders nothing when the
	// server has no history service (older core, or history disabled).
	import { onMount } from 'svelte';
	import type { HistorySelector, HistorySeriesInfo } from '$lib/api/v2/clients/history_service_pb';
	import type { DevicesStoreDevice } from '$lib/stores/devices-stream';
	import { HistoryServiceClient, errorMessage, isAborted, isHistoryUnavailable } from '$lib/stores/history-client';
	import { dedupeLabels, makeLabeler } from '$lib/history/names';
	import { planDevice, planZone, type ChartPlan } from '$lib/history/model';
	import { MIN_SPAN_MS, presetMs, refreshMs, type RangePreset } from '$lib/history/range';
	import Button from '$lib/components/ui/button/button.svelte';
	import HistoryCharts from './history-charts.svelte';
	import RangePicker from './range-picker.svelte';
	import EventsLog from './events-log.svelte';
	import ActionsLog from './actions-log.svelte';
	import { ChevronRightIcon } from '@lucide/svelte';
	import { cn } from '$lib/utils';

	let {
		selector,
		devices,
		zone = false,
		markerSelector = undefined,
		moreTitle = 'More'
	}: {
		/** What to chart: a device (device_ids) or a zone (zone_id). */
		selector: HistorySelector;
		/** For display names. */
		devices: readonly DevicesStoreDevice[];
		/** Plan charts per attribute family across devices rather than per device. */
		zone?: boolean;
		/** When set, matching events are drawn as markers on every chart. */
		markerSelector?: HistorySelector;
		/** Title of the collapsed block of secondary charts. */
		moreTitle?: string;
	} = $props();

	const LOG_TABS = ['events', 'actions'] as const;
	// One crosshair across every chart of the section, "More" block included.
	const syncKey = `history-${Math.random().toString(36).slice(2)}`;

	let status = $state<'loading' | 'ready' | 'unavailable' | 'error'>('loading');
	let listError = $state<string | null>(null);
	let infos = $state.raw<HistorySeriesInfo[]>([]);

	let preset = $state<RangePreset>('24h');
	let custom = $state<{ startMs: number; endMs: number } | null>(null);
	let tick = $state(0);
	// Presets follow "now" while live. A drag-zoomed range is fixed.
	let live = $state(true);
	const following = $derived(live && custom === null);
	// The range handed to the logs. It is fixed when the range is chosen (and
	// "now" is open-ended) so the lists do not reset on every refresh.
	let logRange = $state({ startMs: Date.now() - presetMs('24h'), endMs: 0 });

	let logTab = $state<'events' | 'actions'>('events');
	let moreOpen = $state(false);

	//****************************** Series list ******************************//

	$effect(() => {
		const sel = selector;
		void tick;
		const ctl = new AbortController();
		HistoryServiceClient.listSeries({ selector: sel }, { signal: ctl.signal })
			.then((res) => {
				infos = res.series;
				status = 'ready';
			})
			.catch((err) => {
				if (isAborted(err)) return;
				if (isHistoryUnavailable(err)) {
					status = 'unavailable';
					return;
				}
				listError = errorMessage(err);
				status = 'error';
			});
		return () => ctl.abort();
	});

	//****************************** Chart plans ******************************//

	let mainPlans = $state.raw<ChartPlan[]>([]);
	let morePlans = $state.raw<ChartPlan[]>([]);
	let mainJson = '';
	let moreJson = '';
	// Replan when the series or names change, but keep the old plans when the
	// result is identical so charts are not rebuilt on every devices-stream update.
	$effect(() => {
		const set = zone
			? planZone(infos, makeLabeler(devices, 'zone'), makeLabeler(devices, 'zone-attr'))
			: planDevice(infos, makeLabeler(devices, 'device'), new Set(infos.map((i) => i.key?.endpointId).filter((e) => e !== '0')).size > 1);
		const main = dedupeLabels(set.main, zone);
		const more = dedupeLabels(set.more, zone);
		const mj = JSON.stringify(main);
		if (mj !== mainJson) {
			mainJson = mj;
			mainPlans = main;
		}
		const oj = JSON.stringify(more);
		if (oj !== moreJson) {
			moreJson = oj;
			morePlans = more;
		}
	});

	//****************************** Refresh ******************************//

	// Refresh at a rate suited to the preset while the page is visible, and at
	// once when it becomes visible again after being hidden.
	$effect(() => {
		if (!following) return;
		const id = setInterval(() => {
			if (!document.hidden) tick++;
		}, refreshMs(preset));
		return () => clearInterval(id);
	});

	onMount(() => {
		const onVisible = () => {
			if (!document.hidden && following) tick++;
		};
		document.addEventListener('visibilitychange', onVisible);
		return () => document.removeEventListener('visibilitychange', onVisible);
	});

	function setLive(on: boolean) {
		live = on;
		if (on) tick++;
	}

	//****************************** Range ******************************//

	function selectPreset(p: RangePreset) {
		preset = p;
		custom = null;
		logRange = { startMs: Date.now() - presetMs(p), endMs: 0 };
		tick++;
	}

	function zoom(startMs: number, endMs: number) {
		if (endMs - startMs < MIN_SPAN_MS) {
			const mid = (startMs + endMs) / 2;
			startMs = mid - MIN_SPAN_MS / 2;
			endMs = mid + MIN_SPAN_MS / 2;
		}
		custom = { startMs: Math.round(startMs), endMs: Math.round(endMs) };
		logRange = { ...custom };
	}
</script>

{#if status !== 'unavailable'}
	<section class="grid min-w-0 gap-3">
		<div class="flex flex-wrap items-center justify-between gap-2">
			<h2 class="text-sm font-medium text-muted-foreground">History</h2>
			{#if status === 'ready' && infos.length > 0}
				<RangePicker
					{preset}
					zoomed={custom !== null}
					{live}
					onpreset={selectPreset}
					onreset={() => selectPreset(preset)}
					onlive={setLive}
				/>
			{/if}
		</div>

		{#if status === 'loading'}
			<div class="h-40 animate-pulse rounded-xl border bg-muted/30"></div>
		{:else if status === 'error'}
			<p class="rounded-xl border bg-card/50 p-4 text-sm text-destructive">{listError}</p>
		{:else}
			{#if infos.length === 0}
				<p class="rounded-xl border bg-card/50 p-4 text-sm text-muted-foreground">No history recorded yet.</p>
			{:else}
				<HistoryCharts plans={mainPlans} {preset} {custom} {tick} {markerSelector} {syncKey} onzoom={zoom} />
				{#if morePlans.length > 0}
					<div class="grid min-w-0 gap-3">
						<button
							type="button"
							class="flex cursor-pointer select-none items-center gap-1.5 text-sm text-muted-foreground transition-colors hover:text-foreground"
							aria-expanded={moreOpen}
							onclick={() => (moreOpen = !moreOpen)}
						>
							<ChevronRightIcon class={cn('size-4 transition-transform duration-200', moreOpen && 'rotate-90')} />
							{moreTitle}
						</button>
						{#if moreOpen}
							<HistoryCharts plans={morePlans} {preset} {custom} {tick} {syncKey} onzoom={zoom} />
						{/if}
					</div>
				{/if}
			{/if}

			<div class="grid min-w-0 gap-2">
				<div class="flex items-center gap-1">
					{#each LOG_TABS as tab (tab)}
						<Button
							variant={logTab === tab ? 'secondary' : 'ghost'}
							size="sm"
							class={cn('h-7 cursor-pointer px-2.5 capitalize', logTab === tab && 'font-semibold')}
							onclick={() => (logTab = tab)}
						>
							{tab}
						</Button>
					{/each}
				</div>
				{#if logTab === 'events'}
					<EventsLog {selector} startMs={logRange.startMs} endMs={logRange.endMs} {devices} showDevice={zone} {tick} />
				{:else}
					<ActionsLog {selector} startMs={logRange.startMs} endMs={logRange.endMs} {devices} showDevice={zone} {tick} />
				{/if}
			</div>
		{/if}
	</section>
{/if}
