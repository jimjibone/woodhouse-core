// uPlot option builders for the history chart: the numeric plot and the state
// lanes beneath it. Both share the x range, the left gutter and a cursor sync
// key so they behave as one chart.

import uPlot from 'uplot';
import type { Unit } from '$lib/api/v2/clients/client_service_pb';
import { lineColorIndices, type ChartPlan } from './model';
import type { ChartData } from './data';
import { rgba, stateColor, type ChartTheme } from './colors';
import { formatWithUnit } from './format';

export type Opts = Omit<uPlot.Options, 'width' | 'height'>;

export type Marker = { tsMs: number; label: string };

/**
 * The data a chart draws from. Options hold the ref, not the data, so a
 * refresh only swaps ref.current and calls setData: the chart is not rebuilt,
 * and the cursor and tooltip survive live updates.
 */
export type ChartRef = { data: ChartData; markers: Marker[] };

export type ChartCallbacks = {
	/** A drag-selection finished: the selected span in seconds. */
	onSelect: (fromSec: number, toSec: number) => void;
	onCursor: (u: uPlot) => void;
	onEnter: (u: uPlot) => void;
	onLeave: (u: uPlot) => void;
};

export const AXIS_SIZE = 64;
export const LANE_HEIGHT = 34;
export const LANE_AXIS_HEIGHT = 48;
const FONT = '11px system-ui, sans-serif';

export const planUnits = (plan: ChartPlan): Unit[] => {
	const units: Unit[] = [];
	for (const l of plan.lines) if (!units.includes(l.unit)) units.push(l.unit);
	return units;
};

export const laneBlockHeight = (lanes: number) => lanes * LANE_HEIGHT + LANE_AXIS_HEIGHT;

const common = (ref: ChartRef, syncKey: string, cb: ChartCallbacks): Partial<Opts> => ({
	legend: { show: false },
	cursor: {
		x: true,
		y: false,
		points: { size: 6 },
		drag: { x: true, y: false, setScale: false },
		// Every chart in a history section shares the key, so hovering one
		// moves the crosshair on all of them. Only time is synced: the y
		// scales differ per chart (and lanes have none).
		sync: { key: syncKey, setSeries: false, scales: ['x', null] }
	},
	select: { show: true, left: 0, top: 0, width: 0, height: 0 },
	scales: { x: { time: true, range: () => [ref.data.startSec, ref.data.endSec] } },
	hooks: {
		setSelect: [
			(u) => {
				const w = u.select.width;
				if (w > 6) {
					const from = u.posToVal(u.select.left, 'x');
					const to = u.posToVal(u.select.left + w, 'x');
					u.setSelect({ left: 0, top: 0, width: 0, height: 0 }, false);
					cb.onSelect(from, to);
				}
			}
		],
		setCursor: [(u) => cb.onCursor(u)],
		ready: [
			(u) => {
				u.over.addEventListener('mouseenter', () => cb.onEnter(u));
				u.over.addEventListener('mouseleave', () => cb.onLeave(u));
				u.over.style.touchAction = 'pan-y';
			}
		]
	}
});

function shadeGaps(u: uPlot, data: ChartData, theme: ChartTheme) {
	if (data.gaps.length === 0) return;
	const { ctx, bbox } = u;
	ctx.save();
	ctx.fillStyle = rgba(theme.fg, 0.07);
	for (const [gs, ge] of data.gaps) {
		const x0 = Math.max(u.valToPos(gs, 'x', true), bbox.left);
		const x1 = Math.min(u.valToPos(ge, 'x', true), bbox.left + bbox.width);
		if (x1 > x0) ctx.fillRect(x0, bbox.top, x1 - x0, bbox.height);
	}
	ctx.restore();
}

function drawMarkers(u: uPlot, markers: Marker[], theme: ChartTheme) {
	if (markers.length === 0) return;
	const { ctx, bbox } = u;
	const r = uPlot.pxRatio;
	ctx.save();
	ctx.beginPath();
	ctx.rect(bbox.left, bbox.top, bbox.width, bbox.height);
	ctx.clip();
	for (const m of markers) {
		const x = u.valToPos(m.tsMs / 1000, 'x', true);
		if (x < bbox.left || x > bbox.left + bbox.width) continue;
		ctx.strokeStyle = rgba(theme.fg, 0.18);
		ctx.lineWidth = r;
		ctx.beginPath();
		ctx.moveTo(x, bbox.top);
		ctx.lineTo(x, bbox.top + bbox.height);
		ctx.stroke();
		const y = bbox.top + bbox.height;
		ctx.fillStyle = rgba(theme.fg, 0.7);
		ctx.beginPath();
		ctx.moveTo(x - 4 * r, y);
		ctx.lineTo(x + 4 * r, y);
		ctx.lineTo(x, y - 7 * r);
		ctx.closePath();
		ctx.fill();
	}
	ctx.restore();
}

/**
 * The aligned data for mainOptions: x, the lines, then (with bands) the min
 * and max helper series.
 */
export function mainAligned(data: ChartData): uPlot.AlignedData {
	const aligned: (number | null)[][] = [...data.main];
	if (data.min && data.max) aligned.push(...data.min, ...data.max);
	return [data.x, ...aligned] as uPlot.AlignedData;
}

/**
 * The numeric plot: lines (with an optional min/max band) or counter bars.
 * withBands must match whether ref.data has min and max.
 */
export function mainOptions(
	plan: ChartPlan,
	ref: ChartRef,
	withBands: boolean,
	theme: ChartTheme,
	hidden: ReadonlySet<string>,
	syncKey: string,
	hasLanes: boolean,
	cb: ChartCallbacks
): Opts {
	const units = planUnits(plan);
	const hasRight = units.length > 1;
	const n = plan.lines.length;
	const colorIdx = lineColorIndices(plan);
	const scaleOf = (unit: Unit) => `y${units.indexOf(unit)}`;
	const base = common(ref, syncKey, cb);
	const grid = { stroke: rgba(theme.grid, 0.8), width: 1 };

	const series: uPlot.Series[] = [{}];
	plan.lines.forEach((l, i) => {
		const c = theme.series[colorIdx[i] % theme.series.length];
		const show = !hidden.has(l.key);
		if (plan.bars) {
			series.push({
				label: l.label,
				scale: scaleOf(l.unit),
				show,
				stroke: rgba(c, 1),
				fill: rgba(c, 0.65),
				width: 0,
				paths: uPlot.paths.bars!({ size: [0.8, 48], gap: 1 }),
				points: { show: false }
			});
		} else {
			series.push({
				label: l.label,
				scale: scaleOf(l.unit),
				show,
				stroke: rgba(c, 1),
				width: 1.5,
				dash: l.dashed ? [6, 4] : undefined,
				spanGaps: false,
				paths: l.stepped ? uPlot.paths.stepped!({ align: 1 }) : undefined,
				points: { size: 4, fill: rgba(c, 1) }
			});
		}
	});

	const bands: uPlot.Band[] = [];
	if (withBands) {
		// Hidden helper series carry the min and max; a band fills between them.
		for (let i = 0; i < n; i++) {
			series.push({ scale: scaleOf(plan.lines[i].unit), stroke: 'transparent', width: 0, points: { show: false } });
		}
		for (let i = 0; i < n; i++) {
			series.push({ scale: scaleOf(plan.lines[i].unit), stroke: 'transparent', width: 0, points: { show: false } });
		}
		for (let i = 0; i < n; i++) {
			if (hidden.has(plan.lines[i].key) || plan.lines[i].stepped) continue;
			const c = theme.series[colorIdx[i] % theme.series.length];
			bands.push({ series: [1 + 2 * n + i, 1 + n + i], fill: rgba(c, 0.14) });
		}
	}

	const scales: uPlot.Scales = { ...base.scales };
	units.forEach((_, i) => {
		scales[`y${i}`] = plan.bars
			? { range: (_u, _min, max) => [0, max > 0 ? max * 1.1 : 1] }
			: { auto: true };
	});

	const axes: uPlot.Axis[] = [
		{
			stroke: rgba(theme.muted, 1),
			font: FONT,
			grid,
			ticks: { show: false },
			// With lanes the time axis labels live under the lanes.
			...(hasLanes ? { size: 8, gap: 0, values: (_u: uPlot, s: number[]) => s.map(() => '') } : {})
		}
	];
	units.forEach((unit, i) => {
		axes.push({
			scale: `y${i}`,
			side: i === 0 ? 3 : 1,
			size: AXIS_SIZE,
			stroke: rgba(theme.muted, 1),
			font: FONT,
			grid: i === 0 ? grid : { show: false },
			ticks: { show: false },
			values: (_u, splits) => splits.map((v) => (v == null ? '' : formatWithUnit(v, unit)))
		});
	});

	const opts = {
		...base,
		padding: [8, hasRight ? 0 : 12, 0, 0],
		scales,
		axes,
		series,
		bands,
		hooks: {
			...base.hooks,
			drawClear: [(u: uPlot) => shadeGaps(u, ref.data, theme)],
			draw: hasLanes ? [] : [(u: uPlot) => drawMarkers(u, ref.markers, theme)]
		}
	} as Opts;
	return opts;
}

/** The state lanes, drawn as coloured bands, with the time axis beneath. */
export function laneOptions(
	ref: ChartRef,
	theme: ChartTheme,
	syncKey: string,
	hasRight: boolean,
	cb: ChartCallbacks
): Opts {
	const base = common(ref, syncKey, cb);
	return {
		...base,
		padding: [2, hasRight ? AXIS_SIZE : 12, 0, AXIS_SIZE],
		series: [{}],
		axes: [
			{
				stroke: rgba(theme.muted, 1),
				font: FONT,
				grid: { show: false },
				ticks: { show: false },
				size: LANE_AXIS_HEIGHT
			}
		],
		hooks: {
			...base.hooks,
			drawClear: [(u) => shadeGaps(u, ref.data, theme)],
			draw: [
				(u) => {
					drawLanes(u, ref.data, theme);
					drawMarkers(u, ref.markers, theme);
				}
			]
		}
	} as Opts;
}

function drawLanes(u: uPlot, data: ChartData, theme: ChartTheme) {
	const { ctx, bbox } = u;
	const r = uPlot.pxRatio;
	const n = data.lanes.length;
	if (n === 0) return;
	const laneH = bbox.height / n;
	const bandH = Math.min(16 * r, laneH - 14 * r);
	ctx.save();
	ctx.beginPath();
	ctx.rect(bbox.left, bbox.top, bbox.width, bbox.height);
	ctx.clip();
	ctx.textBaseline = 'middle';
	// uPlot leaves the context aligned for axis text; labels start at the left.
	ctx.textAlign = 'left';
	data.lanes.forEach((lane, li) => {
		const top = bbox.top + li * laneH;
		// Lane name above the band.
		ctx.font = `${11 * r}px system-ui, sans-serif`;
		ctx.fillStyle = rgba(theme.muted, 1);
		ctx.fillText(lane.label, bbox.left + 2 * r, top + 7 * r, bbox.width - 4 * r);
		const bandTop = top + laneH - bandH - 3 * r;
		// Faint track so empty periods are visible.
		ctx.fillStyle = rgba(theme.fg, 0.05);
		ctx.fillRect(bbox.left, bandTop, bbox.width, bandH);
		ctx.font = `${10 * r}px system-ui, sans-serif`;
		for (let i = 0; i < lane.ts.length; i++) {
			const a = Math.max(lane.ts[i], data.startSec);
			const b = i + 1 < lane.ts.length ? lane.ts[i + 1] : data.tailSec;
			if (b <= a) continue;
			const { color, alpha } = stateColor(theme, lane.values[i]);
			const x0 = Math.max(u.valToPos(a, 'x', true), bbox.left);
			const x1 = Math.min(u.valToPos(b, 'x', true), bbox.left + bbox.width);
			if (x1 - x0 < 0.5) continue;
			ctx.fillStyle = rgba(color, alpha);
			ctx.fillRect(x0, bandTop, x1 - x0, bandH);
			const text = lane.values[i];
			const tw = ctx.measureText(text).width;
			if (tw + 8 * r < x1 - x0) {
				ctx.fillStyle = alpha < 0.5 ? rgba(theme.muted, 1) : 'rgba(255,255,255,0.95)';
				ctx.fillText(text, x0 + 4 * r, bandTop + bandH / 2);
			}
		}
	});
	ctx.restore();
}
