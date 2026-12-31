// Helper containers core runs next to a client, on a private network.

import type { Companion, InstalledCompanion } from '$lib/api/v2/clients/install_service_pb';
import { schemaProperties, type ConfigValues } from './schema';

export const companionName = (c: Companion | undefined): string => c?.webUi || c?.id || '';

export const companionDeviceList = (c: Companion | undefined) => c?.permissions?.devices ?? [];

/** True when the config values turn the companion on. */
export const companionOn = (c: Companion, values: ConfigValues): boolean =>
	c.enabledWhenKey === '' || (values[c.enabledWhenKey] ?? '') === c.enabledWhenValue;

/**
 * Whether a companion core reported would be on with the unsaved settings.
 * Core's answer is kept when there is no form, or the value cannot be known
 * because the schema is unknown.
 */
export function liveCompanionOn(
	ic: InstalledCompanion,
	values: ConfigValues | undefined,
	schemaJson: string | undefined
): boolean {
	const c = ic.companion;
	if (!c || !values) return ic.enabled;
	if (c.enabledWhenKey && schemaJson === undefined && !(c.enabledWhenKey in values)) return ic.enabled;
	return companionOn(c, values);
}

/** The title of a setting, or its key. */
export function settingTitle(schemaJson: string | undefined, key: string): string {
	const title = schemaProperties(schemaJson)[key]?.title;
	return typeof title === 'string' && title ? title : key;
}

/** The companion_devices to send; complete is false while a path is empty. */
export function companionDevicePaths(companions: Companion[], paths: Record<string, string[]>) {
	const list = companions
		.filter((c) => companionDeviceList(c).length > 0)
		.map((c) => ({
			companionId: c.id,
			devicePaths: companionDeviceList(c).map((_, i) => (paths[c.id]?.[i] ?? '').trim())
		}));
	return { list, complete: list.every((d) => d.devicePaths.every((p) => p !== '')) };
}
