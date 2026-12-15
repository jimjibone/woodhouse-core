// Text for the read-only status cards.
import type { SystemJoinResult, SystemSlot, UpdateReport } from '$lib/api/v2/clients/system_service_pb';

export type Tone = 'green' | 'blue' | 'red' | 'muted';
export type SlotBadge = { label: string; tone: Tone };

/** "2d 3h", "4h 10m", "5m 2s" for an uptime in seconds. */
export function formatUptime(seconds: bigint | number): string {
	const s = Math.max(0, Math.floor(Number(seconds)));
	const d = Math.floor(s / 86400);
	const h = Math.floor((s % 86400) / 3600);
	const m = Math.floor((s % 3600) / 60);
	if (d > 0) return `${d}d ${h}h`;
	if (h > 0) return `${h}h ${m}m`;
	if (m > 0) return `${m}m ${s % 60}s`;
	return `${s}s`;
}

/** Badges for a slot: where it runs from, whether it boots next, whether it failed. */
export function slotBadges(slot: Pick<SystemSlot, 'booted' | 'primary' | 'state'>): SlotBadge[] {
	const out: SlotBadge[] = [];
	if (slot.booted) out.push({ label: 'Running', tone: 'green' });
	if (slot.primary && !slot.booted) out.push({ label: 'Boots next', tone: 'blue' });
	if (slot.state === 'bad') out.push({ label: 'Failed', tone: 'red' });
	return out;
}

/** Which stage of a failed update a report is about. */
export function stageText(stage: string): string {
	switch (stage) {
		case 'health-check':
			return 'Failed its checks';
		case 'boot':
			return 'Did not start';
	}
	return stage || 'Failed';
}

/** The outcome of the last WiFi change, or empty if there is none worth showing. */
export function joinText(join: Pick<SystemJoinResult, 'result' | 'ssid' | 'message'> | undefined): string {
	if (!join || join.result === '' || join.result === 'connected') return '';
	const name = join.ssid ? ` to ${join.ssid}` : '';
	let what: string;
	switch (join.result) {
		case 'wrong-password':
			what = 'The password was wrong';
			break;
		case 'not-found':
			what = 'The network was not found';
			break;
		case 'no-address':
			what = 'The network gave no address';
			break;
		case 'timeout':
			what = 'Joining timed out';
			break;
		case 'unsupported-security':
			what = 'The network security is not supported';
			break;
		case 'pending':
			return `Switching${name}...`;
		default:
			what = join.message || 'Joining failed';
	}
	return `Could not switch${name}. ${what}. The device stayed on its old network.`;
}

/** When a report was made, or the raw text if it is not a date. */
export function reportTime(report: Pick<UpdateReport, 'time'>): string {
	const d = new Date(report.time);
	return isNaN(d.getTime()) ? report.time : d.toLocaleString();
}

/** The newest report about a version, or undefined. Reports come oldest first. */
export function reportFor(reports: UpdateReport[] | undefined, version: string): UpdateReport | undefined {
	if (!reports || !version) return undefined;
	for (let i = reports.length - 1; i >= 0; i--) {
		if (reports[i].version === version) return reports[i];
	}
	return undefined;
}
