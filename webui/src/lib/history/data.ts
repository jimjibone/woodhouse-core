// Turns QuerySeries results into uPlot-ready aligned data for one chart plan.
// All times handed to uPlot are in seconds (uPlot's time scale).

import {
	HistoryResolution,
	type HistoryGap,
	type HistorySeries,
	type QuerySeriesResponse
} from '$lib/api/v2/clients/history_service_pb';
import type { ChartPlan, SeriesKey } from './model';
import { seriesKey } from './model';

export type LaneData = {
	key: SeriesKey;
	label: string;
	/** Transition times in seconds, oldest first. */
	ts: number[];
	/** The value in effect from each transition. */
	values: string[];
};

export type ChartData = {
	/** Shared x values, seconds. */
	x: number[];
	/** Per plan line: the mean (settings: last value; counters: increase), null where absent. */
	main: (number | null)[][];
	/** Per plan line: min and max, only when some line is bucketed and the plan is not bars. All null for settings. */
	min: (number | null)[][] | null;
	max: (number | null)[][] | null;
	lanes: LaneData[];
	/** Gaps (core not running) in seconds. */
	gaps: [number, number][];
	startSec: number;
	endSec: number;
	/** Where recorded data can extend to: the end of the range, or now if earlier. */
	tailSec: number;
	/** True when nothing at all was found for this plan in the range. */
	empty: boolean;
};

const sec = (ms: bigint | number) => Number(ms) / 1000;

type Points = { ts: number[]; mean: number[]; min: number[]; max: number[] };

function numericPoints(s: HistorySeries | undefined, bars: boolean, stepped: boolean): Points {
	const n = s?.numeric;
	if (!n) return { ts: [], mean: [], min: [], max: [] };
	const ts = n.tsMs.map(sec);
	if (!bars) {
		// Settings plot the last value of each bucket, with no band.
		if (stepped && n.last.length === ts.length) return { ts, mean: n.last, min: n.last, max: n.last };
		return { ts, mean: n.mean, min: n.min, max: n.max };
	}
	// Counters draw the increase: over each bucket when bucketed, since the
	// previous sample when raw. The server computes both (reset-aware).
	if (n.increase.length === ts.length) {
		return { ts, mean: n.increase, min: n.increase, max: n.increase };
	}
	// Fallback for a server that sends no increase: derive it from the totals
	// (a drop is a counter reset, so the new value is the increase). Only
	// valid for raw samples.
	const inc: number[] = [];
	const outTs: number[] = [];
	for (let i = 1; i < ts.length; i++) {
		const d = n.mean[i] - n.mean[i - 1];
		outTs.push(ts[i]);
		inc.push(d >= 0 ? d : n.mean[i]);
	}
	return { ts: outTs, mean: inc, min: inc, max: inc };
}

function gapBetween(gaps: [number, number][], a: number, b: number): boolean {
	for (const [gs, ge] of gaps) if (gs < b && ge > a) return true;
	return false;
}

// Resamples a series on the shared x values. Numeric lines are interpolated
// between their own points (stepped ones hold the last value), never before
// the first point. Values carry across gaps (core not running): a gap
// between two points holds the earlier value, and after the last point the
// value is held up to the tail of the range.
function fill(
	p: { ts: number[] },
	vals: number[],
	x: number[],
	stepped: boolean,
	bars: boolean,
	gaps: [number, number][]
): (number | null)[] {
	const out: (number | null)[] = new Array(x.length).fill(null);
	const ts = p.ts;
	const n = ts.length;
	let j = -1;
	for (let k = 0; k < x.length; k++) {
		const t = x[k];
		while (j + 1 < n && ts[j + 1] <= t) j++;
		if (j < 0) continue;
		if (ts[j] === t) {
			out[k] = vals[j];
			continue;
		}
		if (bars) continue;
		if (j === n - 1 || stepped) {
			// Carry the last value forward (to the tail).
			out[k] = vals[j];
			continue;
		}
		// Hold across a gap instead of interpolating.
		if (gapBetween(gaps, ts[j], ts[j + 1])) {
			out[k] = vals[j];
			continue;
		}
		const f = (t - ts[j]) / (ts[j + 1] - ts[j]);
		out[k] = vals[j] + (vals[j + 1] - vals[j]) * f;
	}
	return out;
}

const toGaps = (gaps: HistoryGap[]): [number, number][] =>
	gaps.map((g) => [sec(g.startMs), sec(g.endMs)] as [number, number]);

export function buildChartData(plan: ChartPlan, resp: QuerySeriesResponse, startMs: number, endMs: number): ChartData {
	const byKey = new Map<SeriesKey, HistorySeries>();
	for (const s of resp.series) byKey.set(seriesKey(s.info?.key), s);
	const gaps = toGaps(resp.gaps);
	const startSec = startMs / 1000;
	const endSec = endMs / 1000;
	const tailSec = Math.min(endSec, Date.now() / 1000);
	// Bucketed points get a min/max band. RAW resolution is bucketed on the fly
	// too when a series has more samples than fit (bucketMs > 0).
	// Settings (stepped lines) never get a band, so they do not count here.
	const aggregated =
		!plan.bars &&
		plan.lines.some((l) => !l.stepped) &&
		(resp.resolution !== HistoryResolution.RAW ||
			plan.lines.some((l) => (byKey.get(l.key)?.numeric?.bucketMs ?? 0n) > 0n));

	const pts = plan.lines.map((l) => numericPoints(byKey.get(l.key), plan.bars, l.stepped));
	const xs = new Set<number>();
	for (const p of pts) for (const t of p.ts) xs.add(t);
	// A point at the tail lets lines run on to the right edge.
	if (!plan.bars && xs.size > 0) xs.add(Math.max(tailSec, Math.max(...xs)));
	let x = [...xs].sort((a, b) => a - b);
	const hasNumeric = x.length > 0;
	if (!hasNumeric) x = [startSec, endSec];

	const main: (number | null)[][] = [];
	const min: (number | null)[][] = [];
	const max: (number | null)[][] = [];
	plan.lines.forEach((l, i) => {
		const p = pts[i];
		main.push(fill(p, p.mean, x, l.stepped, plan.bars, gaps));
		if (aggregated) {
			// Settings (stepped) get no band.
			const none = () => new Array<number | null>(x.length).fill(null);
			min.push(l.stepped ? none() : fill(p, p.min, x, false, false, gaps));
			max.push(l.stepped ? none() : fill(p, p.max, x, false, false, gaps));
		}
	});

	const lanes: LaneData[] = plan.lanes.map((l) => {
		const st = byKey.get(l.key)?.states;
		return { key: l.key, label: l.label, ts: st ? st.tsMs.map(sec) : [], values: st ? [...st.values] : [] };
	});

	return {
		x,
		main,
		min: aggregated ? min : null,
		max: aggregated ? max : null,
		lanes,
		gaps,
		startSec,
		endSec,
		tailSec,
		empty: !hasNumeric && lanes.every((l) => l.ts.length === 0)
	};
}

/** The index of the last transition at or before t, or -1. */
export function laneIndexAt(lane: LaneData, t: number): number {
	let lo = 0;
	let hi = lane.ts.length - 1;
	let ans = -1;
	while (lo <= hi) {
		const mid = (lo + hi) >> 1;
		if (lane.ts[mid] <= t) {
			ans = mid;
			lo = mid + 1;
		} else hi = mid - 1;
	}
	return ans;
}

/** The index of the x value nearest t. */
export function nearestIndex(x: number[], t: number): number {
	if (x.length === 0) return -1;
	let lo = 0;
	let hi = x.length - 1;
	while (lo < hi) {
		const mid = (lo + hi) >> 1;
		if (x[mid] < t) lo = mid + 1;
		else hi = mid;
	}
	if (lo > 0 && t - x[lo - 1] < x[lo] - t) return lo - 1;
	return lo;
}
