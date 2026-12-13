import { createClient, ConnectError, Code } from '@connectrpc/connect';
import { ClientInstallService } from '$lib/api/v2/clients/install_service_pb';
import { userTransport } from './user-service-client';

const client = createClient(ClientInstallService, userTransport);

/** True for an aborted call (the request was superseded or the view closed). */
export function isAborted(err: unknown): boolean {
	return (
		(err instanceof ConnectError && err.code === Code.Canceled) ||
		(err instanceof DOMException && err.name === 'AbortError')
	);
}

export function errorMessage(err: unknown): string {
	if (err instanceof ConnectError) return err.rawMessage || err.message;
	return err instanceof Error ? err.message : String(err);
}

// What core's DisabledService says for every RPC; GetEngineStatus carries it
// in its error field instead of failing.
const DISABLED_MESSAGE = 'the client installer is not available';

/** True when a message is the one core's DisabledService reports. */
export function isDisabledMessage(msg: string): boolean {
	return msg.startsWith(DISABLED_MESSAGE);
}

/**
 * True when the installer is off or failed to start: core then serves a
 * DisabledService that answers FailedPrecondition. Unimplemented (a core
 * without the service) is treated the same.
 */
export function isInstallerDisabled(err: unknown): boolean {
	if (!(err instanceof ConnectError)) return false;
	if (err.code === Code.Unimplemented) return true;
	return err.code === Code.FailedPrecondition && isDisabledMessage(err.rawMessage);
}

export function isAlreadyExists(err: unknown): boolean {
	return err instanceof ConnectError && err.code === Code.AlreadyExists;
}

export function isInvalidArgument(err: unknown): boolean {
	return err instanceof ConnectError && err.code === Code.InvalidArgument;
}

export { client as InstallServiceClient };
