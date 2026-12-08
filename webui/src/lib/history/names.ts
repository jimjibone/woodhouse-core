// Display names for history series, resolved from the devices stream.

import { Service_ServiceType as ST } from '$lib/api/v2/clients/client_service_pb';
import type { HistorySeriesInfo } from '$lib/api/v2/clients/history_service_pb';
import type { DevicesStoreDevice } from '$lib/stores/devices-stream';
import { endpointLabel, findEndpoint, findService } from '$lib/device';
import { toHeadlineCase } from '$lib/tools/headline-case';
import type { ChartPlan, Labeler } from './model';

export const deviceName = (devices: readonly DevicesStoreDevice[], id: string): string => {
	const d = devices.find((it) => it.id === id);
	return d?.name ? d.name : id;
};

/** The endpoint's label, or '' for the root endpoint or an unknown device. */
export const endpointName = (devices: readonly DevicesStoreDevice[], deviceID: string, endpointID: string): string => {
	const d = devices.find((it) => it.id === deviceID);
	const ep = d ? findEndpoint(d, endpointID) : undefined;
	return ep ? endpointLabel(ep) : endpointID === '0' ? '' : `Endpoint ${endpointID}`;
};

const attrTitle = (id: string) => toHeadlineCase(id);

// The auto-generated "Endpoint N" label carries no information on a device with
// a single non-root endpoint, so it is dropped there. Real labels are kept.
const seriesEndpointName = (devices: readonly DevicesStoreDevice[], deviceID: string, endpointID: string): string => {
	const ep = endpointName(devices, deviceID, endpointID);
	if (!/^Endpoint /.test(ep)) return ep;
	const d = devices.find((it) => it.id === deviceID);
	const nonRoot = d ? d.endpoints.filter((e) => e.id !== '0').length : 0;
	return nonRoot <= 1 ? '' : ep;
};

// Attribute names too generic to stand alone in a label.
const GENERIC_ATTRS = new Set(['value', 'on', 'state', 'level']);

export type LabelMode = 'device' | 'zone' | 'zone-attr';

/**
 * Series names. 'device': "<endpoint> <attribute>" (the device name is the page
 * title). 'zone': "<device> / <endpoint>", for charts holding one attribute
 * across devices. 'zone-attr': the same plus the attribute, for mixed charts.
 */
export function makeLabeler(devices: readonly DevicesStoreDevice[], mode: LabelMode): Labeler {
	return (info: HistorySeriesInfo) => {
		const k = info.key;
		if (!k) return '';
		const ep = seriesEndpointName(devices, k.deviceId, k.endpointId);
		let attr: string;
		if (info.serviceType === ST.GENERIC) {
			attr = `${toHeadlineCase(k.serviceId)} ${attrTitle(k.attributeId)}`;
		} else if (k.attributeId === 'value') {
			attr = serviceWord(k.serviceId);
		} else if (GENERIC_ATTRS.has(k.attributeId)) {
			attr = `${serviceWord(k.serviceId)} ${attrTitle(k.attributeId)}`;
		} else {
			attr = attrTitle(k.attributeId);
		}
		if (mode !== 'device') {
			const dev = deviceName(devices, k.deviceId);
			const base = ep ? `${dev} / ${ep}` : dev;
			return mode === 'zone-attr' ? `${base} ${attr}` : base;
		}
		return ep ? `${ep} ${attr}` : attr;
	};
}

/** The title of an attribute family in a zone, e.g. "Temperature" or "Thermostat Heating Setpoint". */
export function familyTitle(info: HistorySeriesInfo): string {
	const svc = toHeadlineCase(ST[info.serviceType] ?? 'service');
	const attr = attrTitle(info.key?.attributeId ?? '');
	return svc.toLowerCase() === attr.toLowerCase() ? svc : `${svc} ${attr}`;
}

const SERVICE_NAMES: Record<string, string> = { on_off: 'Switch', binary_input: 'Input' };
const serviceWord = (svc: string) => SERVICE_NAMES[svc] ?? toHeadlineCase(svc);

/**
 * Makes labels unique within each chart by appending the service name, then
 * the attribute name, to duplicates. Never uses id fragments.
 */
export function dedupeLabels(plans: ChartPlan[], _zone: boolean): ChartPlan[] {
	const fix = <T extends { key: string; label: string }>(items: T[]): T[] => {
		const dup = (list: T[]) => {
			const counts = new Map<string, number>();
			for (const it of list) counts.set(it.label, (counts.get(it.label) ?? 0) + 1);
			return (it: T) => (counts.get(it.label) ?? 0) > 1;
		};
		let isDup = dup(items);
		const pass1 = items.map((it) => {
			if (!isDup(it)) return it;
			const svc = it.key.split('|')[2] ?? '';
			return { ...it, label: `${it.label} / ${serviceWord(svc)}` };
		});
		isDup = dup(pass1);
		return pass1.map((it) => {
			if (!isDup(it)) return it;
			const attr = it.key.split('|')[3] ?? '';
			return { ...it, label: `${it.label} ${toHeadlineCase(attr)}` };
		});
	};
	return plans.map((p) => ({ ...p, lines: fix(p.lines), lanes: fix(p.lanes) }));
}

/** "<device> / <endpoint> / <service>" for an event or action target; parts that add nothing are left out. */
export function targetName(
	devices: readonly DevicesStoreDevice[],
	deviceID: string,
	endpointID: string,
	serviceID: string,
	withDevice: boolean
): string {
	const d = devices.find((it) => it.id === deviceID);
	const srv = d ? findService(d, endpointID, serviceID) : undefined;
	const parts: string[] = [];
	if (withDevice) parts.push(deviceName(devices, deviceID));
	const ep = endpointName(devices, deviceID, endpointID);
	if (ep) parts.push(ep);
	parts.push(toHeadlineCase(srv?.alias ? srv.alias : serviceID));
	return parts.join(' / ');
}
