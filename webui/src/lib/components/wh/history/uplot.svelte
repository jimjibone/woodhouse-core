<script lang="ts">
	// Thin Svelte 5 wrapper around uPlot: creates the chart once the container
	// has a width, rebuilds it when the options change, tracks the container
	// size, and destroys it on unmount. The caller owns options and data.
	import { untrack } from 'svelte';
	import uPlot from 'uplot';
	import 'uplot/dist/uPlot.min.css';
	import { cn } from '$lib/utils';

	let {
		options,
		data,
		height,
		class: className = ''
	}: {
		options: Omit<uPlot.Options, 'width' | 'height'>;
		data: uPlot.AlignedData;
		height: number;
		class?: string;
	} = $props();

	let el = $state<HTMLDivElement>();
	let width = $state(0);
	let inst: uPlot | undefined;
	const sized = $derived(width > 0);

	// Rebuild when the options (or the first usable size) change.
	$effect(() => {
		const opts = options;
		if (!el || !sized) return;
		const target = el;
		const u = new uPlot({ ...opts, width: untrack(() => width), height }, untrack(() => data), target);
		inst = u;
		return () => {
			u.destroy();
			if (inst === u) inst = undefined;
		};
	});

	// New data with the same options updates in place.
	$effect(() => {
		const d = data;
		inst?.setData(d);
	});

	$effect(() => {
		const w = width;
		const h = height;
		if (inst && w > 0) inst.setSize({ width: w, height: h });
	});
</script>

<div bind:this={el} bind:clientWidth={width} class={cn('w-full min-w-0 overflow-hidden', className)}></div>
