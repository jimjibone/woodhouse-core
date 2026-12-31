import { ContainerStatus } from '$lib/api/v2/clients/install_service_pb';

type StatusView = { label: string; variant: 'default' | 'secondary' | 'destructive' | 'outline'; cls: string };

/** How a container's status is shown. desiredRunning is the client's. */
export function statusView(status: ContainerStatus, desiredRunning: boolean): StatusView {
	switch (status) {
		case ContainerStatus.RUNNING:
			return { label: 'Running', variant: 'outline', cls: 'border-green-600/50 text-green-700 dark:text-green-400' };
		case ContainerStatus.RESTARTING:
			return { label: 'Restarting', variant: 'outline', cls: 'border-amber-500/60 text-amber-700 dark:text-amber-400' };
		case ContainerStatus.PULLING:
			return { label: 'Downloading', variant: 'outline', cls: 'border-sky-500/60 text-sky-700 dark:text-sky-400' };
		case ContainerStatus.ERROR:
			return { label: 'Error', variant: 'destructive', cls: '' };
		case ContainerStatus.EXITED:
			return desiredRunning
				? { label: 'Exited', variant: 'destructive', cls: '' }
				: { label: 'Stopped', variant: 'secondary', cls: '' };
		case ContainerStatus.CREATED:
			return { label: desiredRunning ? 'Created' : 'Stopped', variant: 'secondary', cls: '' };
		case ContainerStatus.MISSING:
			return { label: desiredRunning ? 'Waiting' : 'Stopped', variant: 'secondary', cls: '' };
	}
	return { label: 'Unknown', variant: 'secondary', cls: '' };
}
