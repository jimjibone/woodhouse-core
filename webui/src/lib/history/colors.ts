// Resolves the app's CSS theme tokens into canvas-safe colours for uPlot.

/** sRGB channels 0-255 plus alpha 0-1. */
export type Rgb = [number, number, number, number];

/** The colour as a CSS string with its own alpha scaled by a. */
export const rgba = (c: Rgb, a = 1): string => `rgba(${c[0]},${c[1]},${c[2]},${+(a * c[3]).toFixed(3)})`;

let scratch: CanvasRenderingContext2D | null = null;

/**
 * Resolves any CSS colour expression (including var(--token) and oklch())
 * to sRGB by letting the browser compute it and reading a painted pixel.
 */
export function resolveRgb(host: HTMLElement, expr: string): Rgb {
	const probe = document.createElement('span');
	probe.style.color = expr;
	host.appendChild(probe);
	const computed = getComputedStyle(probe).color;
	probe.remove();
	if (!scratch) {
		const canvas = document.createElement('canvas');
		canvas.width = canvas.height = 1;
		scratch = canvas.getContext('2d', { willReadFrequently: true });
	}
	if (!scratch) return [128, 128, 128, 1];
	scratch.clearRect(0, 0, 1, 1);
	scratch.fillStyle = '#808080';
	scratch.fillStyle = computed;
	scratch.fillRect(0, 0, 1, 1);
	const d = scratch.getImageData(0, 0, 1, 1).data;
	return [d[0], d[1], d[2], d[3] / 255];
}

export type ChartTheme = {
	fg: Rgb;
	muted: Rgb;
	grid: Rgb;
	popover: Rgb;
	series: Rgb[];
	on: Rgb;
	off: Rgb;
};

// Extra hues for charts with more series than the five theme chart tokens.
const EXTRA: Rgb[] = [
	[14, 165, 233, 1],
	[168, 85, 247, 1],
	[236, 72, 153, 1]
];

export function readTheme(host: HTMLElement): ChartTheme {
	const series = [1, 2, 3, 4, 5].map((i) => resolveRgb(host, `var(--chart-${i})`)).concat(EXTRA);
	return {
		fg: resolveRgb(host, 'var(--foreground)'),
		muted: resolveRgb(host, 'var(--muted-foreground)'),
		grid: resolveRgb(host, 'var(--border)'),
		popover: resolveRgb(host, 'var(--popover)'),
		series,
		on: [34, 197, 94, 1],
		off: resolveRgb(host, 'var(--muted-foreground)')
	};
}

const hash = (s: string): number => {
	let h = 0;
	for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) >>> 0;
	return h;
};

/** The lane colour for a state value: green for true/on, muted for false/off, else by value. */
export function stateColor(theme: ChartTheme, value: string): { color: Rgb; alpha: number } {
	switch (value) {
		case 'true':
		case 'on':
			return { color: theme.on, alpha: 0.85 };
		case 'false':
		case 'off':
			return { color: theme.off, alpha: 0.3 };
	}
	return { color: theme.series[hash(value) % theme.series.length], alpha: 0.85 };
}
