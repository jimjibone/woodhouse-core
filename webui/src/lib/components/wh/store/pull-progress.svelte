<script lang="ts">
	import type { PullProgress } from '$lib/api/v2/clients/install_service_pb';
	import { Progress } from '$lib/components/ui/progress';
	import { formatBytes, formatDuration } from './format';

	let { pull }: { pull: PullProgress | undefined } = $props();

	const done = $derived(Number(pull?.bytesDone ?? 0n));
	const total = $derived(Number(pull?.bytesTotal ?? 0n));
	const known = $derived(pull?.totalKnown === true && total > 0);
	const percent = $derived(known ? Math.min(100, (done / total) * 100) : undefined);
	const eta = $derived(Number(pull?.etaMs ?? 0n));
</script>

<div class="grid gap-1" aria-live="off">
	<Progress value={percent ?? null} aria-label="Image download progress" />
	<div class="flex flex-wrap justify-between gap-x-3 text-xs text-muted-foreground">
		<span>
			{#if known}
				{formatBytes(done)} of {formatBytes(total)} ({Math.floor(percent ?? 0)}%)
			{:else if done > 0}
				{formatBytes(done)} downloaded
			{:else}
				Starting download
			{/if}
		</span>
		{#if eta > 0}
			<span>about {formatDuration(eta)} left</span>
		{/if}
	</div>
</div>
