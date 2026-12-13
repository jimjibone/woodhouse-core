const UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];

/** Human-readable byte count, e.g. "12.3 MiB". */
export function formatBytes(n: number | bigint): string {
	let v = Number(n);
	if (!isFinite(v) || v < 0) return '0 B';
	let i = 0;
	while (v >= 1024 && i < UNITS.length - 1) {
		v /= 1024;
		i++;
	}
	return (i === 0 || v >= 100 ? v.toFixed(0) : v.toFixed(1)) + ' ' + UNITS[i];
}

/** Short duration such as "2d 3h", "4m 10s" or "12s". */
export function formatDuration(ms: number): string {
	const s = Math.max(0, Math.floor(ms / 1000));
	const d = Math.floor(s / 86400);
	const h = Math.floor((s % 86400) / 3600);
	const m = Math.floor((s % 3600) / 60);
	const sec = s % 60;
	if (d > 0) return `${d}d ${h}h`;
	if (h > 0) return `${h}h ${m}m`;
	if (m > 0) return `${m}m ${sec}s`;
	return `${sec}s`;
}

/** Local date and time for a millisecond timestamp; "never" for zero. */
export function formatTime(ms: bigint | number): string {
	const n = Number(ms);
	return n === 0 ? 'never' : new Date(n).toLocaleString();
}
