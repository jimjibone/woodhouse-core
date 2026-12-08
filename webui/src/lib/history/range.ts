export type RangePreset = '1h' | '24h' | '7d' | '30d' | '1y';

const HOUR = 3600 * 1000;
const DAY = 24 * HOUR;

export const PRESETS: readonly { id: RangePreset; label: string; ms: number }[] = [
	{ id: '1h', label: '1h', ms: HOUR },
	{ id: '24h', label: '24h', ms: DAY },
	{ id: '7d', label: '7d', ms: 7 * DAY },
	{ id: '30d', label: '30d', ms: 30 * DAY },
	{ id: '1y', label: '1y', ms: 365 * DAY }
];

export const presetMs = (p: RangePreset): number => PRESETS.find((x) => x.id === p)?.ms ?? DAY;

/**
 * How often a live preset refreshes. Roughly one refresh per few pixels of
 * movement at typical widths: short ranges move visibly every few seconds,
 * a year barely moves in an hour.
 */
export const refreshMs = (p: RangePreset): number => {
	switch (p) {
		case '1h':
			return 5 * 1000;
		case '24h':
			return 15 * 1000;
		case '7d':
			return 60 * 1000;
		case '30d':
			return 5 * 60 * 1000;
		default:
			return 15 * 60 * 1000;
	}
};

/** The smallest range a drag-zoom may select. */
export const MIN_SPAN_MS = 10 * 1000;
