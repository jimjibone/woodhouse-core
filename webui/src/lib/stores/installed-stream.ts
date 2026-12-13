import { type Subscriber, writable } from 'svelte/store';
import { ConnectError, Code, type Client, type CallOptions } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import {
	ClientInstallService,
	WatchInstalledRequestSchema,
	type InstalledClient
} from '$lib/api/v2/clients/install_service_pb';
import { InstallServiceClient, isInstallerDisabled, errorMessage } from './install-client';
import { Streamer, type HeartbeatHandler } from './streamer';

export type InstalledStoreType = {
	connected: boolean;
	backoff: number;
	// True once the first full list has arrived (an empty list is a list).
	loaded: boolean;
	installed: InstalledClient[];
	// The installer is off or failed to start.
	disabled: boolean;
	// The last non-disabled stream error, cleared on the next list.
	error: string;
};

let installedStreamer: Streamer<typeof ClientInstallService> | undefined = undefined;

const { subscribe, update } = writable<InstalledStoreType>(
	{
		connected: false,
		backoff: 0,
		loaded: false,
		installed: [],
		disabled: false,
		error: ''
	},
	(_set: Subscriber<InstalledStoreType>) => {
		if (installedStreamer === undefined) {
			installedStreamer = new Streamer('installed', InstallServiceClient, streamInstalled, installedBackoffHandler);
		} else {
			installedStreamer.restart();
		}

		return () => {
			if (installedStreamer !== undefined) {
				installedStreamer.stop();
			}
		};
	}
);

export const InstalledStore = {
	subscribe
};

const streamInstalled = async (
	client: Client<typeof ClientInstallService>,
	abortSignal: AbortSignal,
	heartbeat: HeartbeatHandler
) => {
	let didConnect = false;
	const request = create(WatchInstalledRequestSchema, {});
	try {
		const options: CallOptions = { signal: abortSignal };
		for await (const response of client.watchInstalled(request, options)) {
			heartbeat();
			didConnect = true;

			// A heartbeat carries no list; an empty list in any other message
			// means nothing is installed.
			if (response.heartbeat) {
				update((prev) => {
					prev.connected = true;
					return prev;
				});
				continue;
			}
			update((prev) => {
				prev.installed = [...response.clients].sort((a, b) =>
					(a.name || a.clientId).localeCompare(b.name || b.clientId)
				);
				prev.loaded = true;
				prev.connected = true;
				prev.disabled = false;
				prev.error = '';
				return prev;
			});
		}
	} catch (err) {
		if (isInstallerDisabled(err)) {
			update((prev) => {
				prev.disabled = true;
				prev.loaded = true;
				prev.installed = [];
				return prev;
			});
			// Nothing to retry quickly: hold until the Streamer's idle abort
			// (about 11 s) ends this attempt.
			await new Promise<void>((resolve) => {
				if (abortSignal.aborted) resolve();
				abortSignal.addEventListener('abort', () => resolve(), { once: true });
			});
		} else if (err instanceof ConnectError) {
			if (err.code !== Code.Unknown && err.code !== Code.Canceled && err.code !== Code.Unauthenticated) {
				console.error('streamInstalled: error stream: (' + err.code + ') ' + err.message);
				update((prev) => {
					prev.error = errorMessage(err);
					return prev;
				});
			}
		}
	}

	update((prev) => {
		prev.connected = false;
		return prev;
	});

	return didConnect;
};

const installedBackoffHandler = (backoff: number) => {
	update((prev) => {
		prev.backoff = backoff;
		return prev;
	});
};
