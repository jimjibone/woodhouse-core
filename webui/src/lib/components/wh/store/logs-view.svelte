<script lang="ts">
	import { tick, untrack } from 'svelte';
	import { toast } from 'svelte-sonner';
	import CopyIcon from '@lucide/svelte/icons/copy';
	import { LogStream } from '$lib/api/v2/clients/install_service_pb';
	import Button from '$lib/components/ui/button/button.svelte';
	import { InstallServiceClient, errorMessage, isAborted } from '$lib/stores/install-client';
	import { cn } from '$lib/utils';

	// restartToken changes whenever the client's container restarts; the
	// stream then starts again (it ends when the container stops).
	// companionId selects a companion's container; restartToken is then its.
	let {
		clientId,
		companionId = '',
		restartToken
	}: { clientId: string; companionId?: string; restartToken: string } = $props();

	const MAX_LINES = 5000;
	const TAIL = 200;
	const RETRY_MS = 3000;

	type Line = { id: number; stderr: boolean; timeMs: number; text: string };

	let lines = $state<Line[]>([]);
	let status = $state<'connecting' | 'streaming' | 'ended' | 'retrying'>('connecting');
	let lastError = $state('');
	let box = $state<HTMLDivElement | undefined>(undefined);
	// Follow the end unless the user has scrolled up.
	let stick = $state(true);
	let nextId = 0;

	const pad = (n: number, w = 2) => String(n).padStart(w, '0');
	const stamp = (ms: number) => {
		if (ms === 0) return '';
		const d = new Date(ms);
		return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}.${pad(d.getMilliseconds(), 3)}`;
	};

	const onScroll = () => {
		if (!box) return;
		stick = box.scrollHeight - box.scrollTop - box.clientHeight < 12;
	};

	const scrollToEnd = async () => {
		await tick();
		if (box && stick) box.scrollTop = box.scrollHeight;
	};

	// The props are getters into the parent's client object, which is
	// replaced by every installed-list message (heartbeats included). A
	// derived string only changes when its value does, so the stream is only
	// restarted on a new client or a container restart.
	const streamKey = $derived(`${clientId}\n${companionId}\n${restartToken}`);

	$effect(() => {
		void streamKey;
		// Nothing the stream reads is a dependency: only streamKey is.
		return untrack(() => follow(clientId, companionId));
	});

	const follow = (clientId: string, companionId: string) => {
		const ctrl = new AbortController();
		let pending: Line[] = [];
		let flushTimer: ReturnType<typeof setTimeout> | undefined;

		// Lines arrive in bursts; apply them in batches to keep the page quick.
		const flush = () => {
			flushTimer = undefined;
			if (pending.length === 0) return;
			const merged = lines.concat(pending);
			pending = [];
			lines = merged.length > MAX_LINES ? merged.slice(merged.length - MAX_LINES) : merged;
			scrollToEnd();
		};

		const sleep = (ms: number) =>
			new Promise<void>((resolve) => {
				const t = setTimeout(resolve, ms);
				ctrl.signal.addEventListener('abort', () => (clearTimeout(t), resolve()), { once: true });
			});

		(async () => {
			lines = [];
			stick = true;
			while (!ctrl.signal.aborted) {
				status = 'connecting';
				let failed = false;
				try {
					// The tail is sent again on every attempt, so start empty.
					lines = [];
					pending = [];
					const stream = InstallServiceClient.streamLogs(
						{ clientId, companionId, tail: TAIL, follow: true, timestamps: true },
						{ signal: ctrl.signal }
					);
					for await (const l of stream) {
						status = 'streaming';
						lastError = '';
						pending.push({
							id: nextId++,
							stderr: l.stream === LogStream.STDERR,
							timeMs: Number(l.timeMs),
							text: l.line
						});
						if (flushTimer === undefined) flushTimer = setTimeout(flush, 100);
					}
				} catch (err) {
					if (isAborted(err) || ctrl.signal.aborted) break;
					failed = true;
					lastError = errorMessage(err);
				}
				if (ctrl.signal.aborted) break;
				flush();
				if (!failed) {
					// The container stopped; wait for a restart.
					status = 'ended';
					return;
				}
				status = 'retrying';
				await sleep(RETRY_MS);
			}
		})();

		return () => {
			ctrl.abort();
			if (flushTimer !== undefined) clearTimeout(flushTimer);
		};
	};

	const copy = async () => {
		const text = lines.map((l) => (l.timeMs ? stamp(l.timeMs) + ' ' : '') + l.text).join('\n');
		try {
			await navigator.clipboard.writeText(text);
			toast.success('Logs copied');
		} catch {
			toast.error('Could not copy', { description: 'The browser did not allow access to the clipboard.' });
		}
	};

	const statusText = $derived(
		status === 'streaming'
			? 'Following'
			: status === 'ended'
				? 'Stream ended (the container stopped)'
				: status === 'retrying'
					? `Waiting for the container${lastError ? ': ' + lastError : ''}`
					: 'Connecting'
	);
</script>

<div class="grid gap-2">
	<div class="flex items-center justify-between gap-2">
		<span class="text-xs text-muted-foreground">{statusText} - {lines.length} lines</span>
		<div class="flex gap-2">
			{#if !stick}
				<Button
					class="cursor-pointer"
					variant="outline"
					size="sm"
					onclick={() => {
						stick = true;
						scrollToEnd();
					}}
				>
					Jump to end
				</Button>
			{/if}
			<Button class="cursor-pointer" variant="outline" size="sm" disabled={lines.length === 0} onclick={copy}>
				<CopyIcon /> Copy
			</Button>
		</div>
	</div>
	<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
	<div
		bind:this={box}
		onscroll={onScroll}
		role="log"
		aria-label="Client logs"
		tabindex="0"
		class="h-96 overflow-auto rounded-lg border bg-muted/30 p-2 font-mono text-xs leading-relaxed"
	>
		{#each lines as l (l.id)}
			<div class={cn('whitespace-pre-wrap break-all', l.stderr && 'text-red-700 dark:text-red-400')}>
				{#if l.timeMs}<span class="mr-2 text-muted-foreground">{stamp(l.timeMs)}</span>{/if}{l.text}
			</div>
		{/each}
		{#if lines.length === 0}
			<div class="text-muted-foreground">No output yet.</div>
		{/if}
	</div>
</div>
