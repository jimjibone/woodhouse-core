// A small JSON Schema reader, validator and config builder for the settings
// form. It handles exactly the subset the catalogue accepts (see
// SettingsFormSubset in woodhouse-sign/catalogue/schema.go): keep the two in
// step. Core remains the validator of record; this only catches mistakes
// early and shows core's error otherwise.

export type StringRules = {
	format?: string; // ipv4, ipv6, hostname, uri
	pattern?: string;
	minLength?: number;
	maxLength?: number;
	enum?: string[];
};

type FieldBase = {
	key: string;
	title: string;
	description: string;
	required: boolean;
};

export type StringField = FieldBase & { kind: 'string'; default?: string; rules: StringRules };
export type NumberField = FieldBase & {
	kind: 'number';
	integer: boolean;
	default?: number;
	minimum?: number;
	maximum?: number;
	enum?: number[];
};
export type BooleanField = FieldBase & { kind: 'boolean'; default?: boolean };
export type ArrayField = FieldBase & {
	kind: 'array';
	default?: string[];
	item: StringRules;
	uniqueItems: boolean;
	minItems?: number;
	maxItems?: number;
};
// A property the renderer cannot handle: edited as raw JSON.
export type RawField = FieldBase & { kind: 'raw'; default?: unknown };

export type FormField = StringField | NumberField | BooleanField | ArrayField | RawField;

export type ParsedSchema = {
	title: string;
	description: string;
	fields: FormField[];
	// The whole schema could not be understood: edit the config as raw JSON.
	rawWhole: boolean;
};

const isObj = (v: unknown): v is Record<string, unknown> => typeof v === 'object' && v !== null && !Array.isArray(v);

const str = (v: unknown): string => (typeof v === 'string' ? v : '');
const num = (v: unknown): number | undefined => (typeof v === 'number' && isFinite(v) ? v : undefined);

function stringRules(o: Record<string, unknown>): StringRules {
	return {
		format: typeof o.format === 'string' ? o.format : undefined,
		pattern: typeof o.pattern === 'string' ? o.pattern : undefined,
		minLength: num(o.minLength),
		maxLength: num(o.maxLength),
		enum: Array.isArray(o.enum) && o.enum.every((e) => typeof e === 'string') ? (o.enum as string[]) : undefined
	};
}

function parseProperty(key: string, o: Record<string, unknown>, required: boolean): FormField {
	const base: FieldBase = { key, title: str(o.title) || key, description: str(o.description), required };
	const raw = (): RawField => ({ ...base, kind: 'raw', default: o.default });
	switch (o.type) {
		case 'string':
			return {
				...base,
				kind: 'string',
				default: typeof o.default === 'string' ? o.default : undefined,
				rules: stringRules(o)
			};
		case 'integer':
		case 'number':
			return {
				...base,
				kind: 'number',
				integer: o.type === 'integer',
				default: num(o.default),
				minimum: num(o.minimum),
				maximum: num(o.maximum),
				enum: Array.isArray(o.enum) && o.enum.every((e) => typeof e === 'number') ? (o.enum as number[]) : undefined
			};
		case 'boolean':
			return { ...base, kind: 'boolean', default: typeof o.default === 'boolean' ? o.default : undefined };
		case 'array': {
			const items = o.items;
			if (!isObj(items) || items.type !== 'string') return raw();
			return {
				...base,
				kind: 'array',
				default: Array.isArray(o.default) ? o.default.filter((e): e is string => typeof e === 'string') : undefined,
				item: stringRules(items),
				uniqueItems: o.uniqueItems === true,
				minItems: num(o.minItems),
				maxItems: num(o.maxItems)
			};
		}
	}
	return raw();
}

/** Reads a config_schema_json. An empty schema has no fields; undefined (schema unknown) edits the config as raw JSON. */
export function parseSchema(schemaJson: string | undefined): ParsedSchema {
	const empty: ParsedSchema = { title: '', description: '', fields: [], rawWhole: false };
	if (schemaJson === undefined) return { ...empty, rawWhole: true };
	const text = schemaJson.trim();
	if (text === '' || text === 'null') return empty;
	let root: unknown;
	try {
		root = JSON.parse(text);
	} catch {
		return { ...empty, rawWhole: true };
	}
	if (!isObj(root)) return { ...empty, rawWhole: true };
	if (Object.keys(root).length === 0) return empty;
	if (root.type !== 'object') return { ...empty, rawWhole: true };

	const props = isObj(root.properties) ? root.properties : {};
	const required = new Set(Array.isArray(root.required) ? root.required.filter((r) => typeof r === 'string') : []);
	const fields: FormField[] = [];
	for (const [key, p] of Object.entries(props)) {
		if (!isObj(p)) continue;
		fields.push(parseProperty(key, p, required.has(key)));
	}
	return { title: str(root.title), description: str(root.description), fields, rawWhole: false };
}

// --- Form state ---

export type Entry = {
	text: string; // string, number and raw fields
	bool: boolean;
	list: string[]; // array fields
	// The user changed it, or it comes from the stored config. Untouched
	// values are left out of the config so the schema default applies.
	set: boolean;
};

export type FormState = {
	entries: Record<string, Entry>;
	// Stored config keys the schema does not list: passed through unchanged.
	extra: Record<string, unknown>;
	// The whole config as text when the schema could not be read.
	rawText: string;
};

function parseConfig(configJson: string): Record<string, unknown> {
	const t = configJson.trim();
	if (t === '') return {};
	try {
		const v = JSON.parse(t);
		return isObj(v) ? v : {};
	} catch {
		return {};
	}
}

function entryFor(f: FormField, stored: unknown, has: boolean): Entry {
	const v = has ? stored : f.default;
	const e: Entry = { text: '', bool: false, list: [], set: has };
	switch (f.kind) {
		case 'string':
			e.text = typeof v === 'string' ? v : '';
			break;
		case 'number':
			e.text = typeof v === 'number' ? String(v) : '';
			break;
		case 'boolean':
			e.bool = typeof v === 'boolean' ? v : false;
			break;
		case 'array':
			e.list = Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : [];
			break;
		case 'raw':
			e.text = v === undefined ? '' : JSON.stringify(v, null, 2);
			break;
	}
	return e;
}

/** Builds the form state from the stored config (empty for a new install). */
export function initialState(schema: ParsedSchema, configJson: string): FormState {
	const cfg = parseConfig(configJson);
	if (schema.rawWhole) {
		const has = Object.keys(cfg).length > 0;
		return { entries: {}, extra: {}, rawText: has ? JSON.stringify(cfg, null, 2) : '' };
	}
	const entries: Record<string, Entry> = {};
	for (const f of schema.fields) {
		entries[f.key] = entryFor(f, cfg[f.key], f.key in cfg);
	}
	const extra: Record<string, unknown> = {};
	const known = new Set(schema.fields.map((f) => f.key));
	for (const [k, v] of Object.entries(cfg)) {
		if (!known.has(k)) extra[k] = v;
	}
	return { entries, extra, rawText: '' };
}

// --- Validation ---

const IPV4 = /^(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(\.(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/;
const HOSTLABEL = /^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$/;

function validIPv6(s: string): boolean {
	if (!/^[0-9A-Fa-f:.]+$/.test(s) || !s.includes(':')) return false;
	try {
		new URL('http://[' + s + ']/');
		return true;
	} catch {
		return false;
	}
}

function validHostname(s: string): boolean {
	const h = s.endsWith('.') ? s.slice(0, -1) : s;
	if (h.length === 0 || h.length > 253) return false;
	return h.split('.').every((l) => HOSTLABEL.test(l));
}

function validURI(s: string): boolean {
	if (!/^[A-Za-z][A-Za-z0-9+.-]*:/.test(s) || /\s/.test(s)) return false;
	try {
		new URL(s);
		return true;
	} catch {
		return false;
	}
}

const FORMAT_LABEL: Record<string, string> = {
	ipv4: 'an IPv4 address such as 192.0.2.10',
	ipv6: 'an IPv6 address',
	hostname: 'a host name such as example-host',
	uri: 'a URI such as https://example.com/'
};

/** Returns an error message for a string value, or '' when it is valid. */
export function checkString(s: string, r: StringRules): string {
	const len = [...s].length;
	if (r.minLength !== undefined && len < r.minLength) return `At least ${r.minLength} characters.`;
	if (r.maxLength !== undefined && len > r.maxLength) return `At most ${r.maxLength} characters.`;
	if (r.enum && !r.enum.includes(s)) return 'Choose one of the listed values.';
	if (r.pattern !== undefined) {
		let re: RegExp | undefined;
		try {
			re = new RegExp(r.pattern, 'u');
		} catch {
			re = undefined; // unusable here; core will check
		}
		if (re && !re.test(s)) return `Does not match the required pattern ${r.pattern}.`;
	}
	switch (r.format) {
		case 'ipv4':
			if (!IPV4.test(s)) return `Must be ${FORMAT_LABEL.ipv4}.`;
			break;
		case 'ipv6':
			if (!validIPv6(s)) return `Must be ${FORMAT_LABEL.ipv6}.`;
			break;
		case 'hostname':
			if (!validHostname(s)) return `Must be ${FORMAT_LABEL.hostname}.`;
			break;
		case 'uri':
			if (!validURI(s)) return `Must be ${FORMAT_LABEL.uri}.`;
			break;
	}
	return '';
}

function checkNumber(text: string, f: NumberField): string {
	const n = Number(text.trim());
	if (text.trim() === '' || !isFinite(n)) return 'Must be a number.';
	if (f.integer && !Number.isInteger(n)) return 'Must be a whole number.';
	if (f.minimum !== undefined && n < f.minimum) return `Must be at least ${f.minimum}.`;
	if (f.maximum !== undefined && n > f.maximum) return `Must be at most ${f.maximum}.`;
	if (f.enum && !f.enum.includes(n)) return 'Choose one of the listed values.';
	return '';
}

/** Key for the error of one array row. */
export const rowKey = (key: string, i: number) => `${key}#${i}`;

export type FormErrors = Record<string, string>;

function included(f: FormField, e: Entry): boolean {
	// Required fields always go into the config; the rest only when set.
	return f.required || e.set;
}

/** Validates the form; an empty result means it can be submitted. */
export function validate(schema: ParsedSchema, state: FormState): FormErrors {
	const errs: FormErrors = {};
	if (schema.rawWhole) {
		const t = state.rawText.trim();
		if (t !== '') {
			try {
				if (!isObj(JSON.parse(t))) errs[''] = 'Must be a JSON object.';
			} catch (err) {
				errs[''] = 'Not valid JSON: ' + (err instanceof Error ? err.message : String(err));
			}
		}
		return errs;
	}
	for (const f of schema.fields) {
		const e = state.entries[f.key];
		if (!e) continue;
		switch (f.kind) {
			case 'string': {
				const text = e.text;
				if (text === '') {
					if (f.required && f.default === undefined) errs[f.key] = 'Required.';
				} else if (included(f, e)) {
					const m = checkString(text, f.rules);
					if (m) errs[f.key] = m;
				}
				break;
			}
			case 'number': {
				if (e.text.trim() === '') {
					if (f.required && f.default === undefined) errs[f.key] = 'Required.';
				} else if (included(f, e)) {
					const m = checkNumber(e.text, f);
					if (m) errs[f.key] = m;
				}
				break;
			}
			case 'array': {
				const rows = e.list.filter((r) => r.trim() !== '');
				e.list.forEach((r, i) => {
					if (r.trim() === '') return;
					const m = checkString(r, f.item);
					if (m) errs[rowKey(f.key, i)] = m;
				});
				if (f.uniqueItems && new Set(rows).size !== rows.length) errs[f.key] = 'Entries must be unique.';
				else if (f.maxItems !== undefined && rows.length > f.maxItems) errs[f.key] = `At most ${f.maxItems} entries.`;
				else if (f.minItems !== undefined && rows.length < f.minItems && included(f, e))
					errs[f.key] = `At least ${f.minItems} entries.`;
				else if (f.required && rows.length === 0 && f.default === undefined) errs[f.key] = 'Required.';
				break;
			}
			case 'raw': {
				const t = e.text.trim();
				if (t === '') {
					if (f.required && f.default === undefined) errs[f.key] = 'Required.';
				} else {
					try {
						JSON.parse(t);
					} catch (err) {
						errs[f.key] = 'Not valid JSON: ' + (err instanceof Error ? err.message : String(err));
					}
				}
				break;
			}
		}
	}
	return errs;
}

/**
 * Builds the config_json to send: stored keys the schema does not list, plus
 * every field that is set (changed by the user or already stored) with a
 * value, plus required fields (their default if left alone). Fields left
 * untouched and empty are omitted so core applies the schema defaults. An
 * empty object becomes "" (defaults). Call validate first.
 */
export function buildConfig(schema: ParsedSchema, state: FormState): string {
	if (schema.rawWhole) {
		const t = state.rawText.trim();
		if (t === '' || t === '{}') return '';
		return JSON.stringify(JSON.parse(t));
	}
	const out: Record<string, unknown> = { ...state.extra };
	for (const f of schema.fields) {
		const e = state.entries[f.key];
		if (!e || !included(f, e)) continue;
		switch (f.kind) {
			case 'string':
				if (e.text !== '') out[f.key] = e.text;
				else if (f.required && f.default !== undefined) out[f.key] = f.default;
				break;
			case 'number':
				if (e.text.trim() !== '') out[f.key] = Number(e.text.trim());
				else if (f.required && f.default !== undefined) out[f.key] = f.default;
				break;
			case 'boolean':
				out[f.key] = e.bool;
				break;
			case 'array': {
				const rows = e.list.filter((r) => r.trim() !== '');
				if (rows.length > 0 || e.set) out[f.key] = rows;
				else if (f.required && f.default !== undefined) out[f.key] = f.default;
				break;
			}
			case 'raw':
				if (e.text.trim() !== '') out[f.key] = JSON.parse(e.text);
				else if (f.required && f.default !== undefined) out[f.key] = f.default;
				break;
		}
	}
	return Object.keys(out).length === 0 ? '' : JSON.stringify(out);
}

// --- Live values ---

// The values of the string settings, by key.
export type ConfigValues = Record<string, string>;

// The "properties" of a schema, even one the form cannot render.
export function schemaProperties(schemaJson: string | undefined): Record<string, Record<string, unknown>> {
	const out: Record<string, Record<string, unknown>> = {};
	try {
		const root: unknown = JSON.parse(schemaJson ?? '');
		if (!isObj(root) || !isObj(root.properties)) return out;
		for (const [k, p] of Object.entries(root.properties)) {
			if (isObj(p)) out[k] = p;
		}
	} catch {
		// unknown or unreadable schema
	}
	return out;
}

/**
 * The string values core would see for the form as it stands, counting schema
 * defaults. A string enum with neither is ''. Keys whose value and default are
 * both unknown are left out.
 */
export function liveValues(schema: ParsedSchema, state: FormState, schemaJson: string | undefined): ConfigValues {
	const out: ConfigValues = {};
	if (schema.rawWhole) {
		for (const [k, p] of Object.entries(schemaProperties(schemaJson))) {
			if (typeof p.default === 'string') out[k] = p.default;
			else if (p.type === 'string') out[k] = '';
		}
		let cfg: unknown;
		try {
			cfg = JSON.parse(state.rawText);
		} catch {
			return out;
		}
		if (!isObj(cfg)) return out;
		for (const [k, v] of Object.entries(cfg)) {
			if (v !== null) out[k] = str(v);
		}
		return out;
	}
	for (const [k, v] of Object.entries(state.extra)) {
		if (typeof v === 'string') out[k] = v;
	}
	for (const f of schema.fields) {
		if (f.kind !== 'string') continue;
		const e = state.entries[f.key];
		out[f.key] = e && included(f, e) && e.text !== '' ? e.text : (f.default ?? '');
	}
	return out;
}
