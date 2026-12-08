<script lang="ts">
	// One history chart: numeric lines (or counter increase bars) on up to two
	// y axes, state series as lanes beneath, optional event markers, gap
	// shading, a legend and a shared cursor tooltip. Drag to zoom.
	import { tick, untrack } from 'svelte';
	import { SvelteSet } from 'svelte/reactivity';
	import { mode } from 'mode-watcher';
	import type uPlot from 'uplot';
	import type { QuerySeriesResponse } from '$lib/api/v2/clients/history_service_pb';
	import { unitLabel } from '$lib/tools/units';
	import { buildChartData, laneIndexAt, nearestIndex, type ChartData } from '$lib/history/data';
	import { lineColorIndices, type ChartPlan } from '$lib/history/model';
	import { readTheme, rgba, stateColor, type ChartTheme } from '$lib/history/colors';
	import { formatNumber, formatTime, formatWithUnit } from '$lib/history/format';
	import {
		laneBlockHeight,
		laneOptions,
		mainAligned,
		mainOptions,
		type ChartCallbacks,
		type ChartRef,
		type Marker
	} from '$lib/history/uplot-options';
	import UPlot from './uplot.svelte';
	import { cn } from '$lib/utils';

	let {
		plan,
		resp,
		startMs,
		endMs,
		markers = [],
		loading = false,
		error = undefined,
		onzoom = undefined,
		syncKey = undefined,
		class: className = ''
	}: {
		plan: ChartPlan;
		/** The query result; undefined until the first response. */
		resp: QuerySeriesResponse | undefined;
		/** The range the response was queried for. */
		startMs: number;
		endMs: number;
		markers?: Marker[];
		loading?: boolean;
		error?: string;
		/** Called with the selected span (ms) when the user drags to zoom. */
		onzoom?: (startMs: number, endMs: number) => void;
		/** Charts with the same key share a crosshair. Unique when unset. */
		syncKey?: string;
		class?: string;
	} = $props();

	const MAIN_HEIGHT = 200;
	const ownKey = `history-${Math.random().toString(36).slice(2)}`;
	const key = $derived(syncKey ?? ownKey);

	let root = $state<HTMLDivElement>();
	let box = $state<HTMLDivElement>();
	let tipEl = $state<HTMLDivElement>();
	let theme = $state.raw<ChartTheme>();
	const hidden = new SvelteSet<string>();

	// Theme colours come from the app's CSS tokens; re-read when the mode flips.
	$effect(() => {
		void mode.current;
		const host = root;
		if (!host) return;
		let cancelled = false;
		// Let mode-watcher apply the class first.
		tick().then(() =>
			requestAnimationFrame(() => {
				if (!cancelled) theme = readTheme(host);
			})
		);
		return () => (cancelled = true);
	});

	const data = $derived(resp ? buildChartData(plan, resp, startMs, endMs) : undefined);

	// The uPlot options draw from ref (see ChartRef). The aligned data below
	// update it as a side effect, so it is current before uPlot's setData (or
	// constructor) reads the new data and redraws.
	const ref: ChartRef = { data: undefined as unknown as ChartData, markers: [] };
	const mainData = $derived.by(() => {
		if (!data) return undefined;
		ref.data = data;
		ref.markers = markers;
		return mainAligned(data);
	});
	const laneData = $derived.by((): uPlot.AlignedData | undefined => {
		if (!data) return undefined;
		ref.data = data;
		ref.markers = markers;
		return [[data.startSec, data.endSec]];
	});
	// Only what changes the chart's structure rebuilds it.
	const ready = $derived(data !== undefined);
	const withBands = $derived(!!(data?.min && data?.max));
	const colorIdx = $derived(lineColorIndices(plan));
	const hasMain = $derived(plan.lines.length > 0);
	const hasLanes = $derived(plan.lanes.length > 0);
	const hasRight = $derived(new Set(plan.lines.map((l) => l.unit)).size > 1);

	let active: uPlot | undefined;
	type TipRow = { label: string; value: string; color?: string; swatch?: string };
	let tip = $state.raw<{ x: number; y: number; time: string; rows: TipRow[] } | null>(null);

	const callbacks: ChartCallbacks = {
		onSelect: (from, to) => {
			if (to - from < 1) return;
			onzoom?.(Math.round(from * 1000), Math.round(to * 1000));
		},
		onEnter: (u) => (active = u),
		onLeave: (u) => {
			if (active === u) active = undefined;
			tip = null;
		},
		onCursor: (u) => {
			if (active !== u || !data || !theme || !box) return;
			const left = u.cursor.left ?? -1;
			if (left < 0) {
				tip = null;
				return;
			}
			const t = u.posToVal(left, 'x');
			const rows: TipRow[] = [];
			const idx = nearestIndex(data.x, t);
			// Series are aligned on a shared x, so a series has no value at the
			// slots where only others changed. Show its last value at or before
			// the cursor (what the step/line shows).
			const valueAt = (col: (number | null)[] | undefined, from: number) => {
				if (!col) return { v: null as number | null, at: -1 };
				for (let j = from; j >= 0; j--) {
					if (col[j] != null) return { v: col[j], at: j };
				}
				return { v: null as number | null, at: -1 };
			};
			const lastIdx = idx >= 0 && data.x[idx] > t && idx > 0 ? idx - 1 : idx;
			plan.lines.forEach((l, i) => {
				if (hidden.has(l.key)) return;
				const c = theme!.series[colorIdx[i] % theme!.series.length];
				const exact = idx >= 0 ? data.main[i]?.[idx] : null;
				const found = exact != null ? { v: exact, at: idx } : valueAt(data.main[i], lastIdx);
				const v = plan.bars ? exact : found.v;
				const at = exact != null ? idx : found.at;
				let value = v == null ? '-' : formatWithUnit(v, l.unit);
				if (v != null && !l.stepped && data.min && data.max && at >= 0) {
					const lo = data.min[i]?.[at];
					const hi = data.max[i]?.[at];
					if (lo != null && hi != null && (lo !== v || hi !== v)) {
						value += ` (min ${formatNumber(lo)}, max ${formatNumber(hi)})`;
					}
				}
				rows.push({ label: l.label, value, swatch: rgba(c, 1) });
			});
			data.lanes.forEach((lane) => {
				const li = laneIndexAt(lane, t);
				const value = li < 0 ? '-' : lane.values[li];
				const swatch = li < 0 ? undefined : rgba(stateColor(theme!, value).color, 1);
				rows.push({ label: lane.label, value, swatch });
			});
			for (const m of markers) {
				if (Math.abs(u.valToPos(m.tsMs / 1000, 'x') - left) < 6) {
					rows.push({ label: 'Event', value: m.label });
				}
			}
			const r = u.over.getBoundingClientRect();
			const b = box.getBoundingClientRect();
			const top = u.cursor.top ?? -1;
			tip = {
				x: r.left - b.left + left,
				y: r.top - b.top + (top >= 0 ? top : r.height / 2),
				time: formatTime(t),
				rows
			};
		}
	};

	const main = $derived.by(() => {
		if (!hasMain || !ready || !theme) return undefined;
		void hidden.size;
		return mainOptions(plan, ref, withBands, theme, hidden, key, hasLanes, callbacks);
	});
	const lanes = $derived.by(() => {
		if (!hasLanes || !ready || !theme) return undefined;
		return laneOptions(ref, theme, key, hasRight, callbacks);
	});

	// Keep the tooltip inside the chart box.
	const tipStyle = $derived.by(() => {
		if (!tip || !box) return '';
		const w = untrack(() => tipEl?.offsetWidth ?? 180);
		const flip = tip.x + 14 + w > box.clientWidth;
		const left = flip ? Math.max(0, tip.x - 14 - w) : tip.x + 14;
		return `left:${left}px;top:${Math.max(0, tip.y - 12)}px`;
	});

	const lineUnits = (u: number) => unitLabel(u).trim();
</script>

<div bind:this={root} class={cn('min-w-0 rounded-xl border bg-card/50 p-3 shadow-sm', className)}>
	<div class="mb-2 flex items-center justify-between gap-2">
		<h3 class="truncate text-sm font-medium">{plan.title}</h3>
		{#if loading}
			<span class="shrink-0 text-xs text-muted-foreground">Loading...</span>
		{/if}
	</div>

	{#if plan.lines.length > 0}
		<div class="mb-2 flex flex-wrap gap-x-3 gap-y-1 text-xs">
			{#each plan.lines as l, i (l.key)}
				{@const c = theme ? theme.series[colorIdx[i] % theme.series.length] : undefined}
				<button
					type="button"
					class={cn(
						'flex min-w-0 max-w-full cursor-pointer items-center gap-1.5 rounded px-1 hover:bg-accent',
						hidden.has(l.key) && 'opacity-40'
					)}
					title={hidden.has(l.key) ? 'Show series' : 'Hide series'}
					onclick={() => (hidden.has(l.key) ? hidden.delete(l.key) : hidden.add(l.key))}
				>
					<span class="size-2.5 shrink-0 rounded-sm" style={c ? `background:${rgba(c, 1)}` : ''}></span>
					<span class="truncate">{l.label}</span>
					{#if lineUnits(l.unit)}<span class="shrink-0 text-muted-foreground">{lineUnits(l.unit)}</span>{/if}
				</button>
			{/each}
		</div>
	{/if}

	<div bind:this={box} class="relative">
		{#if error}
			<p class="py-8 text-center text-sm text-destructive">{error}</p>
		{:else if !resp}
			<div class="h-40 animate-pulse rounded-md bg-muted/50"></div>
		{:else if data?.empty}
			<p class="py-8 text-center text-sm text-muted-foreground">No data in this range.</p>
		{:else if data && theme}
			<div class={cn('transition-opacity', loading && 'opacity-60')}>
				{#if main && mainData}
					<UPlot options={main} data={mainData} height={MAIN_HEIGHT} />
				{/if}
				{#if lanes && laneData}
					<UPlot options={lanes} data={laneData} height={laneBlockHeight(plan.lanes.length)} />
				{/if}
			</div>
			{#if tip}
				<div
					bind:this={tipEl}
					class="pointer-events-none absolute z-10 max-w-[min(24rem,100%)] rounded-md border bg-popover px-2.5 py-1.5 text-xs text-popover-foreground shadow-md"
					style={tipStyle}
				>
					<div class="mb-1 text-muted-foreground">{tip.time}</div>
					<div class="grid gap-0.5">
						{#each tip.rows as row, i (i)}
							<div class="flex min-w-0 items-center gap-1.5">
								<span class="size-2 shrink-0 rounded-sm" style={row.swatch ? `background:${row.swatch}` : ''}></span>
								<span class="min-w-0 truncate text-muted-foreground">{row.label}</span>
								<span class="ml-auto shrink-0 pl-2 font-medium tabular-nums">{row.value}</span>
							</div>
						{/each}
					</div>
				</div>
			{/if}
		{/if}
	</div>
</div>
