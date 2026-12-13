import type { GetCatalogueResponse, GetEngineStatusResponse } from '$lib/api/v2/clients/install_service_pb';
import { InstallServiceClient, errorMessage, isDisabledMessage, isInstallerDisabled } from './install-client';

/**
 * Engine status and catalogue for the Client store pages. Fetched on demand
 * (page load and the Refresh button); installed clients come from the
 * WatchInstalled stream instead.
 */
export class StoreInfo {
	engine = $state<GetEngineStatusResponse | undefined>(undefined);
	catalogue = $state<GetCatalogueResponse | undefined>(undefined);
	loading = $state(false);
	// The installer is off or failed to start.
	disabled = $state(false);
	// A failed call (not the catalogue's own last_error).
	engineError = $state('');
	catalogueError = $state('');

	/** True once both calls have returned at least once. */
	loaded = $state(false);

	async load(refresh = false) {
		this.loading = true;
		const [eng, cat] = await Promise.allSettled([
			InstallServiceClient.getEngineStatus({}),
			InstallServiceClient.getCatalogue({ refresh })
		]);

		let disabled = false;
		if (eng.status === 'fulfilled') {
			this.engine = eng.value;
			this.engineError = '';
			// DisabledService answers GetEngineStatus normally, with its reason.
			if (!eng.value.available && isDisabledMessage(eng.value.error)) disabled = true;
		} else if (isInstallerDisabled(eng.reason)) {
			disabled = true;
		} else {
			this.engineError = errorMessage(eng.reason);
		}

		if (cat.status === 'fulfilled') {
			this.catalogue = cat.value;
			this.catalogueError = '';
		} else if (isInstallerDisabled(cat.reason)) {
			disabled = true;
		} else {
			this.catalogueError = errorMessage(cat.reason);
		}

		this.disabled = disabled;
		this.loaded = true;
		this.loading = false;
	}

	/** True when the catalogue's signature validity has passed. */
	get expired(): boolean {
		const c = this.catalogue;
		return c !== undefined && c.expiresMs !== 0n && Number(c.expiresMs) < Date.now();
	}

	/** True when a catalogue has ever been fetched (or cached). */
	get hasCatalogue(): boolean {
		const c = this.catalogue;
		return c !== undefined && (c.fetchedAtMs !== 0n || c.clients.length > 0);
	}

	/** Why installs are blocked, or empty when they are allowed. */
	get installBlockedReason(): string {
		if (this.disabled) return 'The client store is off.';
		if (this.engine && !this.engine.available) return 'No container engine is available.';
		if (!this.hasCatalogue) return 'No catalogue is available.';
		if (this.expired) return 'The catalogue has expired.';
		return '';
	}
}
