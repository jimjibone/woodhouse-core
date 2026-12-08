import { createClient, ConnectError, Code } from '@connectrpc/connect';
import { HistoryService } from '$lib/api/v2/clients/history_service_pb';
import { userTransport } from './user-service-client';

const client = createClient(HistoryService, userTransport);

/** True for an aborted call (the request was superseded or the view closed). */
export function isAborted(err: unknown): boolean {
	return (
		(err instanceof ConnectError && err.code === Code.Canceled) ||
		(err instanceof DOMException && err.name === 'AbortError')
	);
}

/**
 * True when the server has no history to offer: the service is not
 * implemented (older core) or history recording is disabled.
 */
export function isHistoryUnavailable(err: unknown): boolean {
	// FailedPrecondition is what core's DisabledService returns.
	return (
		err instanceof ConnectError &&
		(err.code === Code.Unimplemented ||
			err.code === Code.PermissionDenied ||
			err.code === Code.FailedPrecondition)
	);
}

export function errorMessage(err: unknown): string {
	if (err instanceof ConnectError) return err.rawMessage || err.message;
	return err instanceof Error ? err.message : String(err);
}

export { client as HistoryServiceClient };
