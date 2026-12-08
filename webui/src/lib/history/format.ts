import type { Unit } from '$lib/api/v2/clients/client_service_pb';
import { unitLabel } from '$lib/tools/units';

/** Formats a number with a sensible number of decimals for its magnitude. */
export function formatNumber(v: number): string {
	if (!Number.isFinite(v)) return '-';
	const a = Math.abs(v);
	let digits = 2;
	if (a >= 1000) digits = 0;
	else if (a >= 100) digits = 1;
	else if (a > 0 && a < 1) digits = 3;
	return v.toLocaleString(undefined, { maximumFractionDigits: digits });
}

/** A number with its unit suffix (durations are in seconds). */
export const formatWithUnit = (v: number, unit: Unit): string => formatNumber(v) + unitLabel(unit);

export const formatTime = (sec: number): string => new Date(sec * 1000).toLocaleString();
