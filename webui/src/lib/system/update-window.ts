// Update window helpers: times, time zones and validation. No UI here.

/** Shortest window the server accepts, in minutes. */
export const MIN_WINDOW_MINUTES = 60;

/** Minutes after midnight as "HH:MM", the format of a time input. */
export function minuteToTime(minute: number): string {
	const m = Math.max(0, Math.min(1439, Math.floor(minute)));
	const hh = String(Math.floor(m / 60)).padStart(2, '0');
	const mm = String(m % 60).padStart(2, '0');
	return `${hh}:${mm}`;
}

/** "HH:MM" as minutes after midnight, or undefined if it is not a valid time. */
export function timeToMinute(time: string): number | undefined {
	const match = /^(\d{1,2}):(\d{2})(?::\d{2})?$/.exec(time.trim());
	if (!match) return undefined;
	const h = Number(match[1]);
	const m = Number(match[2]);
	if (h > 23 || m > 59) return undefined;
	return h * 60 + m;
}

/** Length of a window in minutes. A window that ends before it starts runs over midnight. */
export function windowLength(start: number, end: number): number {
	return (end - start + 1440) % 1440;
}

/** "3 h", "1 h 30 min" or "45 min". */
export function formatMinutes(total: number): string {
	const h = Math.floor(total / 60);
	const m = total % 60;
	if (h === 0) return `${m} min`;
	if (m === 0) return `${h} h`;
	return `${h} h ${m} min`;
}

/** True if the runtime knows the time zone name. An empty name means the server's own zone. */
export function isKnownZone(zone: string): boolean {
	if (zone === '') return true;
	try {
		new Intl.DateTimeFormat('en', { timeZone: zone });
		return true;
	} catch {
		return false;
	}
}

/** The viewer's own IANA time zone, or empty if the browser does not say. */
export function browserZone(): string {
	try {
		return Intl.DateTimeFormat().resolvedOptions().timeZone ?? '';
	} catch {
		return '';
	}
}

/** All zone names the browser knows, plus UTC, sorted. */
export function allZones(): string[] {
	let zones: string[] = [];
	try {
		const supported = (Intl as unknown as { supportedValuesOf?: (key: string) => string[] }).supportedValuesOf;
		if (supported) zones = supported('timeZone');
	} catch {
		// Fall through to the short list.
	}
	const set = new Set<string>(zones);
	set.add('UTC');
	const own = browserZone();
	if (own) set.add(own);
	return [...set].sort((a, b) => a.localeCompare(b));
}

export type ZoneOption = { value: string; label: string };

/**
 * Options for the time zone picker. A stored zone that the browser does not
 * list is kept, so saving the window again does not silently change it. An
 * empty stored zone (the server's own) is offered as its own option.
 */
export function zoneOptions(stored: string, zones: string[] = allZones()): ZoneOption[] {
	const options: ZoneOption[] = zones.map((z) => ({ value: z, label: z }));
	if (stored === '') {
		options.unshift({ value: '', label: "Server's own time zone" });
	} else if (!zones.includes(stored)) {
		options.unshift({ value: stored, label: stored });
	}
	return options;
}

export type WindowDraft = { start: string; end: string; zone: string };

/** An error message for an invalid draft, or an empty string. */
export function validateWindow(draft: WindowDraft): string {
	const start = timeToMinute(draft.start);
	const end = timeToMinute(draft.end);
	if (start === undefined) return 'Enter a start time.';
	if (end === undefined) return 'Enter an end time.';
	if (!isKnownZone(draft.zone)) return 'This browser does not know that time zone.';
	const len = windowLength(start, end);
	if (len < MIN_WINDOW_MINUTES) {
		return `The window must be at least ${MIN_WINDOW_MINUTES} minutes long.`;
	}
	return '';
}

/** Length of a valid draft as text, such as "3 h", or an empty string. */
export function draftLength(draft: WindowDraft): string {
	const start = timeToMinute(draft.start);
	const end = timeToMinute(draft.end);
	if (start === undefined || end === undefined) return '';
	const len = windowLength(start, end);
	return len === 0 ? '' : formatMinutes(len);
}

/** True when the draft would run over midnight. */
export function overMidnight(draft: WindowDraft): boolean {
	const start = timeToMinute(draft.start);
	const end = timeToMinute(draft.end);
	return start !== undefined && end !== undefined && end <= start;
}

/** True when two drafts are the same window. */
export function sameDraft(a: WindowDraft, b: WindowDraft): boolean {
	return a.start === b.start && a.end === b.end && a.zone === b.zone;
}

/** A moment formatted in the window's zone, e.g. "Wed 16 Dec, 02:00"; falls back to the viewer's zone. */
export function formatInZone(ms: number, zone: string): string {
	const opts: Intl.DateTimeFormatOptions = {
		weekday: 'short',
		day: 'numeric',
		month: 'short',
		hour: '2-digit',
		minute: '2-digit',
		hour12: false
	};
	try {
		return new Intl.DateTimeFormat(undefined, zone ? { ...opts, timeZone: zone } : opts).format(new Date(ms));
	} catch {
		return new Intl.DateTimeFormat(undefined, opts).format(new Date(ms));
	}
}

/**
 * An open window (or an install that is due) is reported as the server's
 * present, which the viewer's clock can be a little behind.
 */
export const NOW_SLACK_MS = 90_000;

/** When the window next opens as text: "now (it is open)" or a date and time with its zone. */
export function nextOpenText(nextOpenMs: number, zone: string, nowMs: number): string {
	if (nextOpenMs <= 0) return '';
	if (nextOpenMs <= nowMs + NOW_SLACK_MS) return 'The window is open now.';
	const at = formatInZone(nextOpenMs, zone);
	return zone ? `Opens next on ${at} (${zone}).` : `Opens next on ${at} (your time zone).`;
}
