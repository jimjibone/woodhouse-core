<script lang="ts">
	import { onDestroy } from 'svelte';
	import { toast } from 'svelte-sonner';
	import * as Card from '$lib/components/ui/card';
	import * as Field from '$lib/components/ui/field';
	import Button from '$lib/components/ui/button/button.svelte';
	import Input from '$lib/components/ui/input/input.svelte';
	import { Skeleton } from '$lib/components/ui/skeleton';
	import Combobox from '$lib/components/wh/buttons/combobox.svelte';
	import { clock } from '$lib/stores/clock';
	import { errorMessage } from '$lib/stores/install-client';
	import type { SystemModel } from '$lib/system/system-model.svelte';
	import {
		allZones,
		browserZone,
		draftLength,
		minuteToTime,
		nextOpenText,
		overMidnight,
		sameDraft,
		validateWindow,
		zoneOptions,
		type WindowDraft
	} from '$lib/system/update-window';

	let { model }: { model: SystemModel } = $props();

	const id = $props.id();
	const zones = allZones();
	const suggested = browserZone();

	let now = $state(Date.now());
	onDestroy(clock.subscribe((v) => (now = v)));

	const win = $derived(model.window);
	const configured = $derived(win?.configured ?? true);
	const noOS = $derived(model.mode === 'no-os');

	// What the server holds. With nothing saved yet, the viewer's zone is
	// offered in place of the server's own.
	const stored = $derived.by((): WindowDraft | undefined => {
		const w = win?.window;
		if (!w) return undefined;
		return {
			start: minuteToTime(w.startMinute),
			end: minuteToTime(w.endMinute),
			zone: configured ? w.timeZone : suggested || w.timeZone
		};
	});

	let draft = $state<WindowDraft>({ start: '02:00', end: '05:00', zone: '' });
	let loadedKey = $state('');
	let saving = $state(false);
	let error = $state('');

	const dirty = $derived(stored !== undefined && !sameDraft(draft, stored));

	// Take the server's window in, unless the user is part-way through editing.
	$effect(() => {
		if (!stored) return;
		const key = `${stored.start}|${stored.end}|${stored.zone}|${configured}`;
		if (key === loadedKey) return;
		if (loadedKey === '' || !dirty) draft = { ...stored };
		loadedKey = key;
	});

	const problem = $derived(validateWindow(draft));
	const options = $derived(zoneOptions(configured ? (win?.window?.timeZone ?? '') : suggested, zones));
	const length = $derived(draftLength(draft));
	const next = $derived(win ? nextOpenText(Number(win.nextOpenMs), win.window?.timeZone ?? '', now) : '');

	async function save(event: SubmitEvent) {
		event.preventDefault();
		error = '';
		if (problem) {
			error = problem;
			return;
		}
		const start = draft.start.split(':');
		const end = draft.end.split(':');
		saving = true;
		try {
			await model.saveWindow({
				startMinute: Number(start[0]) * 60 + Number(start[1]),
				endMinute: Number(end[0]) * 60 + Number(end[1]),
				timeZone: draft.zone
			});
			loadedKey = '';
			toast.success('Update window saved');
		} catch (err) {
			error = errorMessage(err);
		} finally {
			saving = false;
		}
	}
</script>

<Card.Root id="window" data-testid="window-card">
	<Card.Header>
		<Card.Title class="text-base">Update window</Card.Title>
		<Card.Description>
			{#if noOS}
				Client updates are installed automatically in this window each day.
			{:else}
				Automatic updates are installed in this window each day. The operating system is updated first, then the
				clients.
			{/if}
		</Card.Description>
	</Card.Header>
	<Card.Content>
		{#if !win}
			{#if model.windowError}
				<p class="text-sm text-destructive break-words">Could not read the update window: {model.windowError}</p>
				<Button class="mt-2 cursor-pointer" variant="outline" size="sm" onclick={() => model.loadWindow()}>Retry</Button
				>
			{:else}
				<Skeleton class="h-24 w-full" />
			{/if}
		{:else}
			<form onsubmit={save} class="grid gap-4" novalidate>
				<div class="grid grid-cols-2 gap-3">
					<Field.Field>
						<Field.Label for="win-start-{id}">Start</Field.Label>
						<Input id="win-start-{id}" type="time" bind:value={draft.start} required />
					</Field.Field>
					<Field.Field>
						<Field.Label for="win-end-{id}">End</Field.Label>
						<Input id="win-end-{id}" type="time" bind:value={draft.end} required />
					</Field.Field>
				</div>
				<Field.Field>
					<Field.Label for="win-zone-{id}">Time zone</Field.Label>
					<Combobox
						id="win-zone-{id}"
						{options}
						bind:value={draft.zone}
						withSearch
						class="w-full"
						contentClass="w-[min(22rem,calc(100vw-2rem))]"
					/>
					{#if !configured}
						<Field.Description data-testid="window-suggestion">
							Not saved yet. {suggested ? 'Your browser time zone is filled in as a suggestion. ' : ''}Until saved, the
							server uses its own time zone (UTC on Woodhouse devices).
						</Field.Description>
					{/if}
				</Field.Field>

				<div class="grid gap-1 text-sm">
					{#if length}
						<p class="text-muted-foreground">
							Window length {length}{overMidnight(draft) ? ', over midnight' : ''}.
						</p>
					{/if}
					{#if next}<p data-testid="window-next">{next}</p>{/if}
				</div>

				{#if error}
					<Field.Error>{error}</Field.Error>
				{:else if dirty && problem}
					<Field.Error>{problem}</Field.Error>
				{/if}
				{#if model.windowError}
					<Field.Error>{model.windowError}</Field.Error>
				{/if}

				<div>
					<Button type="submit" class="cursor-pointer" disabled={saving || (!dirty && configured) || !!problem}>
						{saving ? 'Saving...' : 'Save'}
					</Button>
				</div>
			</form>
		{/if}
	</Card.Content>
</Card.Root>
