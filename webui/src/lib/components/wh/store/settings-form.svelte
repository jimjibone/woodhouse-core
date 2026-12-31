<script lang="ts">
	import { untrack } from 'svelte';
	import PlusIcon from '@lucide/svelte/icons/plus';
	import XIcon from '@lucide/svelte/icons/x';
	import Button from '$lib/components/ui/button/button.svelte';
	import * as Field from '$lib/components/ui/field';
	import Input from '$lib/components/ui/input/input.svelte';
	import { NativeSelect } from '$lib/components/ui/native-select';
	import { Switch } from '$lib/components/ui/switch';
	import { Textarea } from '$lib/components/ui/textarea';
	import {
		buildConfig,
		initialState,
		liveValues,
		parseSchema,
		rowKey,
		validate,
		type ConfigValues,
		type FormField,
		type FormState
	} from './schema';

	// Renders a client's settings from its config_schema_json. Mount it again
	// (with {#key}) to start over with a different schema or config.
	let {
		schemaJson,
		configJson = '',
		serverError = '',
		onValues
	}: {
		// undefined: the schema is not known, edit the config as raw JSON.
		schemaJson: string | undefined;
		// The stored config, to prefill when reconfiguring.
		configJson?: string;
		// A validation error from core (InvalidArgument), shown on the form.
		serverError?: string;
		// Called with the string settings, defaults counted, as they are edited.
		onValues?: (values: ConfigValues) => void;
	} = $props();

	const id = $props.id();

	const schema = untrack(() => parseSchema(schemaJson));
	let fstate = $state<FormState>(untrack(() => initialState(schema, configJson)));
	let showErrors = $state(false);
	const errors = $derived(showErrors ? validate(schema, fstate) : {});

	const values = $derived(liveValues(schema, fstate, schemaJson));
	$effect(() => {
		const v = values;
		// What the callback reads must not become a dependency.
		untrack(() => onValues?.(v));
	});

	/** True when the schema has nothing to configure. */
	export const empty = schema.fields.length === 0 && !schema.rawWhole;

	/**
	 * Validates the form. Returns the config_json to send ("" for the
	 * defaults), or undefined when something is invalid (the errors are then
	 * shown).
	 */
	export function submit(): string | undefined {
		showErrors = true;
		if (Object.keys(validate(schema, fstate)).length > 0) return undefined;
		return buildConfig(schema, fstate);
	}

	const fieldId = (f: FormField) => `setting-${id}-${f.key}`;
</script>

{#if empty}
	<p class="text-sm text-muted-foreground">This client has no settings.</p>
{:else if schema.rawWhole}
	<Field.Group>
		<Field.Field>
			<Field.Label for="setting-{id}-raw">Settings (JSON)</Field.Label>
			<Textarea
				id="setting-{id}-raw"
				class="font-mono text-xs"
				rows={8}
				spellcheck={false}
				placeholder={'{}'}
				bind:value={fstate.rawText}
				aria-invalid={!!errors['']}
			/>
			<Field.Description>
				{schemaJson === undefined
					? "The catalogue has no description of this version's settings, so they are edited as JSON."
					: "This client's settings could not be shown as a form, so they are edited as JSON."}
				Leave empty for the defaults.
			</Field.Description>
			{#if errors['']}<Field.Error>{errors['']}</Field.Error>{/if}
		</Field.Field>
	</Field.Group>
{:else}
	<Field.Group>
		{#each schema.fields as f (f.key)}
			{@const e = fstate.entries[f.key]}
			{@const err = errors[f.key]}
			{#if f.kind === 'boolean'}
				<Field.Field orientation="horizontal">
					<Field.Content>
						<Field.Label for={fieldId(f)}>{f.title}</Field.Label>
						{#if f.description}<Field.Description>{f.description}</Field.Description>{/if}
					</Field.Content>
					<Switch
						id={fieldId(f)}
						checked={e.bool}
						onCheckedChange={(v) => {
							e.bool = v;
							e.set = true;
						}}
					/>
				</Field.Field>
			{:else if f.kind === 'array'}
				<Field.Field>
					<Field.Label for="{fieldId(f)}-0">
						{f.title}{#if f.required}<span class="text-destructive">*</span>{/if}
					</Field.Label>
					{#if f.description}<Field.Description>{f.description}</Field.Description>{/if}
					<div class="grid gap-2">
						{#each e.list as _row, i (i)}
							<div class="flex items-start gap-2">
								<div class="grid flex-1 gap-1">
									{#if f.item.enum}
										<NativeSelect
											id="{fieldId(f)}-{i}"
											bind:value={e.list[i]}
											onchange={() => (e.set = true)}
											aria-invalid={!!errors[rowKey(f.key, i)]}
										>
											<option value="">Choose...</option>
											{#each f.item.enum as opt (opt)}
												<option value={opt}>{opt}</option>
											{/each}
										</NativeSelect>
									{:else}
										<Input
											id="{fieldId(f)}-{i}"
											type="text"
											autocomplete="off"
											bind:value={e.list[i]}
											oninput={() => (e.set = true)}
											aria-invalid={!!errors[rowKey(f.key, i)]}
										/>
									{/if}
									{#if errors[rowKey(f.key, i)]}
										<Field.Error>{errors[rowKey(f.key, i)]}</Field.Error>
									{/if}
								</div>
								<Button
									type="button"
									variant="ghost"
									size="icon"
									aria-label="Remove entry {i + 1}"
									onclick={() => {
										e.list.splice(i, 1);
										e.set = true;
									}}
								>
									<XIcon />
								</Button>
							</div>
						{/each}
						<div>
							<Button
								type="button"
								variant="outline"
								size="sm"
								disabled={f.maxItems !== undefined && e.list.length >= f.maxItems}
								onclick={() => {
									e.list.push('');
									e.set = true;
								}}
							>
								<PlusIcon /> Add
							</Button>
						</div>
					</div>
					{#if err}<Field.Error>{err}</Field.Error>{/if}
				</Field.Field>
			{:else}
				<Field.Field>
					<Field.Label for={fieldId(f)}>
						{f.title}{#if f.required}<span class="text-destructive">*</span>{/if}
					</Field.Label>
					{#if f.kind === 'string' && f.rules.enum}
						<NativeSelect id={fieldId(f)} bind:value={e.text} onchange={() => (e.set = true)} aria-invalid={!!err}>
							{#if f.default === undefined}<option value="">Choose...</option>{/if}
							{#each f.rules.enum as opt (opt)}
								<option value={opt}>{opt}</option>
							{/each}
						</NativeSelect>
					{:else if f.kind === 'number' && f.enum}
						<NativeSelect id={fieldId(f)} bind:value={e.text} onchange={() => (e.set = true)} aria-invalid={!!err}>
							{#if f.default === undefined}<option value="">Choose...</option>{/if}
							{#each f.enum as opt (opt)}
								<option value={String(opt)}>{opt}</option>
							{/each}
						</NativeSelect>
					{:else if f.kind === 'raw'}
						<Textarea
							id={fieldId(f)}
							class="font-mono text-xs"
							rows={4}
							spellcheck={false}
							bind:value={e.text}
							oninput={() => (e.set = true)}
							aria-invalid={!!err}
						/>
					{:else}
						<Input
							id={fieldId(f)}
							type="text"
							inputmode={f.kind === 'number' ? (f.integer ? 'numeric' : 'decimal') : undefined}
							autocomplete="off"
							spellcheck={false}
							bind:value={e.text}
							oninput={() => (e.set = true)}
							aria-invalid={!!err}
						/>
					{/if}
					{#if f.description}<Field.Description>{f.description}</Field.Description>{/if}
					{#if f.kind === 'raw'}
						<Field.Description>Edited as JSON.</Field.Description>
					{/if}
					{#if err}<Field.Error>{err}</Field.Error>{/if}
				</Field.Field>
			{/if}
		{/each}
	</Field.Group>
{/if}
{#if serverError}
	<Field.Error class="mt-3">{serverError}</Field.Error>
{/if}
