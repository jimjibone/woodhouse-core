import { createClient, ConnectError, Code } from '@connectrpc/connect';
import { SystemService } from '$lib/api/v2/clients/system_service_pb';
import { userTransport } from './user-service-client';

const client = createClient(SystemService, userTransport);

/** What core answers for every call except the update window when it is not on woodhouse-os. */
export const NOT_ON_OS_MESSAGE = 'system management is only available on woodhouse-os';

/** True when core is not running on woodhouse-os (a permanent answer, not an outage). */
export function isNotOnOS(err: unknown): boolean {
	return err instanceof ConnectError && err.code === Code.Unavailable && err.rawMessage.includes(NOT_ON_OS_MESSAGE);
}

/**
 * True when the call did not get a real answer: the server or the device
 * agent is down or restarting, or the network dropped. Unavailable is also
 * what core says about the missing OS, so that case is excluded.
 */
export function isUnreachable(err: unknown): boolean {
	if (isNotOnOS(err)) return false;
	if (err instanceof ConnectError) {
		return err.code === Code.Unavailable || err.code === Code.Unknown || err.code === Code.DeadlineExceeded;
	}
	// A failed fetch surfaces as a TypeError.
	return true;
}

/** Per-call options: a hung connection must not stall the poll loop. */
export const CALL_OPTIONS = { timeoutMs: 8000 };

export { client as SystemServiceClient };
