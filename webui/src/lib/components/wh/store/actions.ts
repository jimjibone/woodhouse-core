import { toast } from 'svelte-sonner';
import { InstallServiceClient, errorMessage } from '$lib/stores/install-client';

export type LifecycleAction = 'start' | 'stop' | 'restart';

const past: Record<LifecycleAction, string> = {
	start: 'started',
	stop: 'stopped',
	restart: 'restarted'
};

/**
 * Starts, stops or restarts an installed client. Failures are shown as a
 * toast; the new state arrives through the installed stream. Returns true on
 * success.
 */
export async function runLifecycle(action: LifecycleAction, clientId: string, label: string): Promise<boolean> {
	try {
		const req = { clientId };
		if (action === 'start') await InstallServiceClient.startClient(req);
		else if (action === 'stop') await InstallServiceClient.stopClient(req);
		else await InstallServiceClient.restartClient(req);
		toast.success(`${label} ${past[action]}`);
		return true;
	} catch (err) {
		toast.error(`Could not ${action} ${label}`, { description: errorMessage(err) });
		return false;
	}
}
