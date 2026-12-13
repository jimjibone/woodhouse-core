<script lang="ts">
	import { Progress as ProgressPrimitive } from "bits-ui";
	import { cn, type WithoutChildrenOrChild } from "$lib/utils.js";

	// value null renders an indeterminate bar.
	let {
		ref = $bindable(null),
		class: className,
		max = 100,
		value,
		...restProps
	}: WithoutChildrenOrChild<ProgressPrimitive.RootProps> = $props();
</script>

<ProgressPrimitive.Root
	bind:ref
	data-slot="progress"
	class={cn("bg-primary/20 relative h-2 w-full overflow-hidden rounded-full", className)}
	{value}
	{max}
	{...restProps}
>
	<div
		data-slot="progress-indicator"
		class={cn(
			"bg-primary h-full transition-all",
			value == null && "w-1/3 animate-pulse"
		)}
		style={value == null ? undefined : `width: ${Math.min(100, Math.max(0, (value / (max ?? 100)) * 100))}%`}
	></div>
</ProgressPrimitive.Root>
