<script lang="ts">
	import Button from '$lib/components/ui/button/button.svelte';
	import { PRESETS, type RangePreset } from '$lib/history/range';
	import { ZoomOutIcon } from '@lucide/svelte';
	import { cn } from '$lib/utils';

	let {
		preset,
		zoomed,
		live,
		onpreset,
		onreset,
		onlive
	}: {
		preset: RangePreset;
		/** A custom (drag-zoomed) range is active. */
		zoomed: boolean;
		/** Presets follow "now" and refresh automatically. */
		live: boolean;
		onpreset: (p: RangePreset) => void;
		onreset: () => void;
		onlive: (live: boolean) => void;
	} = $props();
</script>

<div class="flex flex-wrap items-center gap-1.5">
	{#if !zoomed}
		<Button
			variant="ghost"
			size="sm"
			class="h-8 cursor-pointer gap-1.5 px-2 text-xs"
			aria-pressed={live}
			title={live ? 'Updating automatically. Click to pause.' : 'Paused. Click to follow live.'}
			onclick={() => onlive(!live)}
		>
			<span class="relative flex size-2">
				{#if live}
					<span class="absolute inline-flex size-full animate-ping rounded-full bg-green-500 opacity-60"></span>
				{/if}
				<span class={cn('relative inline-flex size-2 rounded-full', live ? 'bg-green-500' : 'bg-muted-foreground/50')}></span>
			</span>
			{live ? 'Live' : 'Paused'}
		</Button>
	{/if}
	<div class="inline-flex rounded-md border bg-card/50 p-0.5" role="group" aria-label="Time range">
		{#each PRESETS as p (p.id)}
			<Button
				variant={!zoomed && preset === p.id ? 'secondary' : 'ghost'}
				size="sm"
				class={cn('h-7 cursor-pointer px-2.5', !zoomed && preset === p.id && 'font-semibold')}
				aria-pressed={!zoomed && preset === p.id}
				onclick={() => onpreset(p.id)}
			>
				{p.label}
			</Button>
		{/each}
	</div>
	{#if zoomed}
		<Button variant="outline" size="sm" class="h-8 cursor-pointer" onclick={onreset}>
			<ZoomOutIcon />
			Reset zoom
		</Button>
	{:else}
		<span class="hidden text-xs text-muted-foreground sm:inline">Drag on a chart to zoom</span>
	{/if}
</div>
