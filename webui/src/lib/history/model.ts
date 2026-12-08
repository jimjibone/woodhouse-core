// Framework-free model for history charts: series identity, chart plans, and
// the planners that turn a list of recorded series into charts.

import { Service_ServiceType as ST, Unit } from '$lib/api/v2/clients/client_service_pb';
import {
	HistorySeriesKind,
	type HistorySeriesInfo,
	type HistorySeriesKey
} from '$lib/api/v2/clients/history_service_pb';
import { Light, PowerMeter, Temperature, Thermostat, serviceByType } from '$lib/schema/zz_services';
import { toHeadlineCase } from '$lib/tools/headline-case';

export type SeriesKey = string;

export const seriesKey = (k: HistorySeriesKey | undefined): SeriesKey =>
	k ? `${k.deviceId}|${k.endpointId}|${k.serviceId}|${k.attributeId}` : '';

/** One numeric series drawn in a chart. */
export type LineSpec = {
	key: SeriesKey;
	label: string;
	unit: Unit;
	/** A setting: drawn stepped, last value per bucket, no min/max band. */
	stepped: boolean;
	/** Lines with the same colour key share a colour. */
	colorKey: string;
	dashed: boolean;
};

/** One state series drawn as a lane under the plot. */
export type LaneSpec = {
	key: SeriesKey;
	label: string;
};

/**
 * A chart: numeric lines (or counter increase bars when bars is set, in which
 * case every line is a counter) plus state lanes underneath.
 */
export type ChartPlan = {
	id: string;
	title: string;
	bars: boolean;
	lines: LineSpec[];
	lanes: LaneSpec[];
};

/** Charts shown up front, and charts kept in a collapsed section. */
export type PlanSet = { main: ChartPlan[]; more: ChartPlan[] };

export type Labeler = (info: HistorySeriesInfo) => string;

/** The palette index of each line of a plan, shared between lines with the same colour key. */
export function lineColorIndices(plan: ChartPlan): number[] {
	const seen = new Map<string, number>();
	return plan.lines.map((l) => {
		if (!seen.has(l.colorKey)) seen.set(l.colorKey, seen.size);
		return seen.get(l.colorKey)!;
	});
}

const isSample = (info: HistorySeriesInfo) => info.kind === HistorySeriesKind.SAMPLE;
const isCounter = (info: HistorySeriesInfo) => info.kind === HistorySeriesKind.COUNTER;
const isState = (info: HistorySeriesInfo) => info.kind === HistorySeriesKind.STATE;

const line = (info: HistorySeriesInfo, label: Labeler, stepped = false): LineSpec => {
	const key = seriesKey(info.key);
	return { key, label: label(info), unit: info.unit, stepped, colorKey: key, dashed: false };
};

/** Setpoint-like numeric attributes are held between changes, not interpolated. */
export const isSteppedAttr = (attributeId: string): boolean => /setpoint|target/.test(attributeId);

/**
 * A setting is a writable attribute per the schema. Services or attributes
 * missing from the schema (generic/open services) fall back to the name.
 */
export function isSetting(info: HistorySeriesInfo): boolean {
	const id = info.key?.attributeId ?? '';
	const attr = serviceByType(info.serviceType)?.attributes.find((a) => a.id === id);
	return attr ? attr.perms === 'rw' : isSteppedAttr(id);
}

const lane = (info: HistorySeriesInfo, label: Labeler): LaneSpec => ({
	key: seriesKey(info.key),
	label: label(info)
});

// Services whose state is never worth charting.
const IGNORED: ReadonlySet<ST> = new Set([ST.IDENTIFY, ST.UPDATE, ST.PAIRING, ST.SHARING]);
// Device-wide diagnostics, kept in a collapsed block on the device page.
const DIAGNOSTIC: ReadonlySet<ST> = new Set([ST.BATTERY, ST.DEVICE_TEMPERATURE, ST.ONLINE, ST.INFO]);
/** Services shown as lanes by device presets. */
const LANE_SERVICES: ReadonlySet<ST> = new Set([ST.PRESENCE, ST.MOTION, ST.CONTACT, ST.BINARY_INPUT, ST.ON_OFF]);

const attrOf = (i: HistorySeriesInfo) => i.key?.attributeId ?? '';

const unitName = (u: Unit): string => (u === Unit.UNDEFINED ? 'Values' : toHeadlineCase(Unit[u] ?? 'values'));

/**
 * Splits numeric lines into charts of at most two units (one y axis each,
 * left and right). Extra units get their own chart.
 */
function splitByUnit(
	id: string,
	title: string,
	bars: boolean,
	lines: LineSpec[],
	lanes: LaneSpec[],
	maxUnits = 2
): ChartPlan[] {
	const units: Unit[] = [];
	for (const l of lines) if (!units.includes(l.unit)) units.push(l.unit);
	if (units.length <= maxUnits) return [{ id, title, bars, lines, lanes }];
	const first = units.slice(0, maxUnits);
	const out: ChartPlan[] = [{ id, title, bars, lines: lines.filter((l) => first.includes(l.unit)), lanes }];
	for (const u of units.slice(maxUnits)) {
		out.push({ id: `${id}:${u}`, title: `${title} (${unitName(u)})`, bars, lines: lines.filter((l) => l.unit === u), lanes: [] });
	}
	return out;
}

/**
 * Groups series by unit: one chart per unit for samples, a bars chart per
 * unit for counters. A chart holding one attribute is titled after it,
 * otherwise after the unit.
 */
function groupByUnit(idPrefix: string, infos: HistorySeriesInfo[], label: Labeler, fixedTitle?: string): ChartPlan[] {
	const out: ChartPlan[] = [];
	const build = (list: HistorySeriesInfo[], counter: boolean) => {
		const units = [...new Set(list.map((i) => i.unit))];
		for (const u of units) {
			const group = list.filter((i) => i.unit === u);
			const attrs = new Set(group.map(attrOf));
			const base = fixedTitle ?? (attrs.size === 1 ? toHeadlineCase([...attrs][0]) : unitName(u));
			out.push({
				id: `${idPrefix}:${counter ? 'counters' : 'samples'}:${u}`,
				title: counter ? `${base} increase` : base,
				bars: counter,
				lines: group.map((i) => line(i, label, !counter && isSetting(i))),
				lanes: []
			});
		}
	};
	build(infos.filter(isSample), false);
	build(infos.filter(isCounter), true);
	return out;
}

const statesPlan = (id: string, title: string, infos: HistorySeriesInfo[], label: Labeler): ChartPlan[] => {
	const states = infos.filter(isState);
	return states.length === 0 ? [] : [{ id, title, bars: false, lines: [], lanes: states.map((i) => lane(i, label)) }];
};

/**
 * Plans a device's charts from its recorded series using per-service presets
 * (thermostat, light, on/off, power meter, binary sensors), then a generic
 * fallback grouping what is left by unit. Battery, device temperature,
 * online and info go into the "more" (diagnostics) set.
 */
export function planDevice(infos: HistorySeriesInfo[], label: Labeler, multiEndpoint: boolean): PlanSet {
	const claimed = new Set<SeriesKey>();
	const take = (i: HistorySeriesInfo) => claimed.add(seriesKey(i.key));
	const groups = new Map<string, HistorySeriesInfo[]>();
	for (const i of infos) {
		if (IGNORED.has(i.serviceType) || DIAGNOSTIC.has(i.serviceType)) continue;
		const gk = `${i.key?.endpointId}|${i.key?.serviceId}`;
		let g = groups.get(gk);
		if (!g) groups.set(gk, (g = []));
		g.push(i);
	}

	const plans: ChartPlan[] = [];
	const stateLanes: LaneSpec[] = [];
	const sfx = (g: HistorySeriesInfo[], base: string) =>
		multiEndpoint && g[0].key ? `${base} (endpoint ${g[0].key.endpointId})` : base;

	for (const [gk, g] of groups) {
		const byAttr = (id: string) => g.find((i) => attrOf(i) === id);
		switch (g[0].serviceType) {
			case ST.THERMOSTAT: {
				const lines: LineSpec[] = [];
				const lanes: LaneSpec[] = [];
				for (const id of [
					Thermostat.attributes.localTemperature,
					Thermostat.attributes.heatingSetpoint,
					Thermostat.attributes.piHeatingDemand,
					Thermostat.attributes.valvePosition
				]) {
					const i = byAttr(id);
					if (i && isSample(i)) {
						lines.push(line(i, label, isSetting(i)));
						take(i);
					}
				}
				const demand = byAttr(Thermostat.attributes.heatingDemand);
				if (demand && isState(demand)) {
					lanes.push(lane(demand, label));
					take(demand);
				}
				if (lines.length > 0 || lanes.length > 0) {
					plans.push(...splitByUnit(`thermostat:${gk}`, sfx(g, 'Thermostat'), false, lines, lanes));
				}
				break;
			}
			case ST.LIGHT: {
				const lines: LineSpec[] = [];
				const lanes: LaneSpec[] = [];
				const br = byAttr(Light.attributes.brightness);
				if (br && isSample(br)) {
					lines.push(line(br, label, isSetting(br)));
					take(br);
				}
				const on = byAttr(Light.attributes.on);
				if (on && isState(on)) {
					lanes.push(lane(on, label));
					take(on);
				}
				if (lines.length > 0 || lanes.length > 0) {
					plans.push(...splitByUnit(`light:${gk}`, sfx(g, 'Light'), false, lines, lanes));
				}
				break;
			}
			case ST.POWER_METER: {
				const power = byAttr(PowerMeter.attributes.power);
				if (power && isSample(power)) {
					plans.push({ id: `power:${gk}`, title: sfx(g, 'Power'), bars: false, lines: [line(power, label)], lanes: [] });
					take(power);
				}
				const energy = byAttr(PowerMeter.attributes.energy);
				if (energy && isCounter(energy)) {
					plans.push({ id: `energy:${gk}`, title: sfx(g, 'Energy'), bars: true, lines: [line(energy, label)], lanes: [] });
					take(energy);
				}
				break;
			}
			default:
				if (LANE_SERVICES.has(g[0].serviceType)) {
					for (const i of g) {
						if (isState(i)) {
							stateLanes.push(lane(i, label));
							take(i);
						}
					}
				}
		}
	}

	// Generic fallback: everything not claimed, grouped by unit; states as lanes.
	const rest = infos.filter(
		(i) => !IGNORED.has(i.serviceType) && !DIAGNOSTIC.has(i.serviceType) && !claimed.has(seriesKey(i.key))
	);
	plans.push(...groupByUnit('other', rest, label));
	for (const i of rest) if (isState(i)) stateLanes.push(lane(i, label));
	if (stateLanes.length > 0) {
		plans.push({ id: 'states', title: 'States', bars: false, lines: [], lanes: stateLanes });
	}

	// Diagnostics.
	const diag = infos.filter((i) => DIAGNOSTIC.has(i.serviceType));
	const more: ChartPlan[] = [
		...groupByUnit('diag:battery', diag.filter((i) => i.serviceType === ST.BATTERY), label, 'Battery'),
		...groupByUnit('diag:devtemp', diag.filter((i) => i.serviceType === ST.DEVICE_TEMPERATURE), label, 'Device temperature'),
		...statesPlan('diag:states', 'Online and info', diag.filter((i) => i.serviceType === ST.ONLINE || i.serviceType === ST.INFO), label)
	];
	return { main: plans, more };
}

// Whether a series belongs on the zone's activity lanes chart.
function isActivity(i: HistorySeriesInfo): boolean {
	if (!isState(i)) return false;
	switch (i.serviceType) {
		case ST.PRESENCE:
		case ST.MOTION:
		case ST.CONTACT:
		case ST.COVER:
			return true;
		case ST.BINARY_INPUT:
		case ST.ON_OFF:
		case ST.LIGHT:
			return attrOf(i) === 'on';
		case ST.THERMOSTAT:
			return attrOf(i) === Thermostat.attributes.heatingDemand;
	}
	return false;
}

/**
 * Plans a zone's charts by meaning: one Temperature chart (sensors, thermostat
 * temperature and dashed setpoints), Humidity, Power (and Energy), and an
 * Activity lanes chart. Everything else goes into the collapsed "more" set,
 * grouped by unit. labelAttr names series with their attribute, for charts
 * that mix attributes.
 */
export function planZone(infos: HistorySeriesInfo[], label: Labeler, labelAttr: Labeler): PlanSet {
	const claimed = new Set<SeriesKey>();
	const take = (list: HistorySeriesInfo[]) => {
		for (const i of list) claimed.add(seriesKey(i.key));
		return list;
	};
	const usable = infos.filter((i) => !IGNORED.has(i.serviceType));
	const main: ChartPlan[] = [];

	const temps = take(
		usable.filter((i) => isSample(i) && i.serviceType === ST.TEMPERATURE && attrOf(i) === Temperature.attributes.temperature)
	);
	const local = take(
		usable.filter((i) => isSample(i) && i.serviceType === ST.THERMOSTAT && attrOf(i) === Thermostat.attributes.localTemperature)
	);
	const setpoints = take(
		usable.filter((i) => isSample(i) && i.serviceType === ST.THERMOSTAT && attrOf(i) === Thermostat.attributes.heatingSetpoint)
	);
	const tempLines: LineSpec[] = [
		...[...temps, ...local].map((i) => ({ ...line(i, label, isSetting(i)), colorKey: i.key?.deviceId ?? '' })),
		...setpoints.map((i) => ({
			...line(i, (x) => `${label(x)} setpoint`, true),
			colorKey: i.key?.deviceId ?? '',
			dashed: true
		}))
	];
	if (tempLines.length > 0) main.push(...splitByUnit('temperature', 'Temperature', false, tempLines, []));

	const hum = take(usable.filter((i) => isSample(i) && i.serviceType === ST.HUMIDITY));
	if (hum.length > 0) main.push(...splitByUnit('humidity', 'Humidity', false, hum.map((i) => line(i, label)), []));

	const power = take(usable.filter((i) => isSample(i) && i.serviceType === ST.POWER_METER && attrOf(i) === PowerMeter.attributes.power));
	if (power.length > 0) main.push(...splitByUnit('power', 'Power', false, power.map((i) => line(i, label)), []));
	const energy = take(usable.filter((i) => isCounter(i) && i.serviceType === ST.POWER_METER && attrOf(i) === PowerMeter.attributes.energy));
	if (energy.length > 0) {
		main.push({ id: 'energy', title: 'Energy increase', bars: true, lines: energy.map((i) => line(i, label)), lanes: [] });
	}

	const activity = take(usable.filter(isActivity));
	main.push(...statesPlan('activity', 'Activity', activity, label));

	const rest = usable.filter((i) => !claimed.has(seriesKey(i.key)));
	const more = [...groupByUnit('more', rest, labelAttr), ...statesPlan('more:states', 'States', rest, labelAttr)];
	return { main, more };
}
