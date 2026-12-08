<script lang="ts">
	// Queries the series of a set of chart plans over the current range and
	// renders one chart per plan. Mounted only when its charts are visible, so
	// a collapsed block costs nothing.
	import { untrack } from 'svelte';
	import type { HistorySelector, QuerySeriesResponse } from '$lib/api/v2/clients/history_service_pb';
	import { HistoryServiceClient, errorMessage, isAborted } from '$lib/stores/history-client';
	import type { ChartPlan } from '$lib/history/model';
	import { presetMs, type RangePreset } from '$lib/history/range';
	import { toHeadlineCase } from '$lib/tools/headline-case';
	import type { Marker } from '$lib/history/uplot-options';
	import HistoryChart from './history-chart.svelte';

	let {
		plans,
		preset,
		custom,
		tick,
		markerSelector = undefined,
		syncKey,
		onzoom
	}: {
		plans: ChartPlan[];
		preset: RangePreset;
		custom: { startMs: number; endMs: number } | null;
		/** Bumped to refresh the current range. */
		tick: number;
		/** When set, matching events are drawn as markers on every chart. */
		markerSelector?: HistorySelector;
		/** Shared by every chart of the section, for one crosshair across them. */
		syncKey: string;
		onzoom: (startMs: number, endMs: number) => void;
	} = $props();

	// The range (and plans) last queried. A query for the same ones is a live
	// refresh: it updates the charts quietly instead of showing "Loading".
	let lastQueryKey = '';

	let resp = $state.raw<QuerySeriesResponse | undefined>(undefined);
	let queried = $state({ startMs: 0, endMs: 0 });
	let loading = $state(false);
	let error = $state<string | undefined>(undefined);
	let markers = $state.raw<Marker[]>([]);
	let width = $state(0);

	// One selector per (device, endpoint, service) with the attributes wanted,
	// so only what is charted is queried.
	function selectorsFor(list: ChartPlan[]) {
		const groups = new Map<string, { deviceId: string; endpointId: string; serviceId: string; ids: Set<string> }>();
		for (const p of list) {
			for (const key of [...p.lines.map((l) => l.key), ...p.lanes.map((l) => l.key)]) {
				const [deviceId, endpointId, serviceId, attr] = key.split('|');
				const gk = `${deviceId}|${endpointId}|${serviceId}`;
				let g = groups.get(gk);
				if (!g) groups.set(gk, (g = { deviceId, endpointId, serviceId, ids: new Set() }));
				g.ids.add(attr);
			}
		}
		return [...groups.values()].map((g) => ({
			deviceIds: [g.deviceId],
			endpointId: g.endpointId,
			serviceIds: [g.serviceId],
			ids: [...g.ids]
		}));
	}

	$effect(() => {
		const list = plans;
		if (list.length === 0) return;
		const p = preset;
		const c = custom;
		void tick;
		const msel = markerSelector;
		const selectors = selectorsFor(list);
		const end = c ? c.endMs : Date.now();
		const start = c ? c.startMs : end - presetMs(p);
		// One point per two pixels is plenty for a line.
		const maxPoints = untrack(() => Math.min(1500, Math.max(100, Math.round(width / 2))));
		const ctl = new AbortController();
		const queryKey = JSON.stringify([p, c, selectors]);
		const refresh = queryKey === lastQueryKey && untrack(() => resp) !== undefined;
		lastQueryKey = queryKey;
		if (!refresh) {
			loading = true;
			error = undefined;
		}
		(async () => {
			try {
				const [res, evs] = await Promise.all([
					HistoryServiceClient.querySeries(
						{ selectors, startMs: BigInt(start), endMs: BigInt(end), maxPoints },
						{ signal: ctl.signal }
					),
					msel
						? HistoryServiceClient.queryEvents(
								{ selector: msel, startMs: BigInt(start), endMs: BigInt(end), limit: 500 },
								{ signal: ctl.signal }
							).catch((err) => {
								if (isAborted(err)) throw err;
								return undefined; // markers are optional
							})
						: Promise.resolve(undefined)
				]);
				resp = res;
				queried = { startMs: start, endMs: end };
				error = undefined;
				markers = evs ? evs.events.map((e) => ({ tsMs: Number(e.tsMs), label: toHeadlineCase(e.eventId) })) : [];
				loading = false;
			} catch (err) {
				if (isAborted(err)) return;
				// A failed live refresh keeps the last good charts up.
				if (!refresh) error = errorMessage(err);
				loading = false;
			}
		})();
		return () => ctl.abort();
	});
</script>

<div bind:clientWidth={width} class="grid min-w-0 gap-3">
	{#each plans as plan (plan.id)}
		<HistoryChart
			{plan}
			{resp}
			startMs={queried.startMs}
			endMs={queried.endMs}
			{markers}
			{loading}
			{error}
			{onzoom}
			{syncKey}
		/>
	{/each}
</div>
