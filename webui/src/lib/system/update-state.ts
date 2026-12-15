// Decision logic for the System page's updates card: what a phase says, and
// the state machine that follows an install or reboot through the outage.
import { OsUpdatePhase, type GetUpdateStatusResponse } from '$lib/api/v2/clients/system_service_pb';

/** True while the updater is doing something. */
export function isBusy(phase: OsUpdatePhase): boolean {
	return phase !== OsUpdatePhase.IDLE;
}

/** True while a progress bar makes sense. */
export function showsProgress(phase: OsUpdatePhase): boolean {
	return phase === OsUpdatePhase.DOWNLOADING || phase === OsUpdatePhase.INSTALLING;
}

export const FAST_POLL_MS = 2000;
export const SLOW_POLL_MS = 30000;
export const DOWN_POLL_MS = 3000;
export const ERROR_POLL_MS = 5000;

/**
 * Time until the next status poll: quick while something is happening or just
 * after a button press, calm during an outage, slow otherwise.
 */
export function pollDelay(o: {
	watching: boolean;
	boosted: boolean;
	unreachable: boolean;
	phase: OsUpdatePhase | undefined;
}): number {
	if (o.unreachable) return o.watching ? DOWN_POLL_MS : ERROR_POLL_MS;
	if (o.watching || o.boosted || (o.phase !== undefined && isBusy(o.phase))) return FAST_POLL_MS;
	return SLOW_POLL_MS;
}

type StatusText = Pick<
	GetUpdateStatusResponse,
	'phase' | 'targetVersion' | 'currentVersion' | 'availableVersion' | 'installedVersion' | 'downloaded' | 'lastResult'
>;

/** One line on what the updater is doing or what is waiting. */
export function stateLine(s: StatusText): string {
	const target = s.targetVersion;
	switch (s.phase) {
		case OsUpdatePhase.CHECKING:
			return 'Checking for a new version...';
		case OsUpdatePhase.DOWNLOADING:
			return target ? `Downloading version ${target}.` : 'Downloading a new version.';
		case OsUpdatePhase.INSTALLING:
			return target ? `Installing version ${target}. Keep the device powered.` : 'Installing. Keep the device powered.';
		case OsUpdatePhase.REBOOTING:
			return target ? `Rebooting into version ${target}...` : 'Rebooting...';
		case OsUpdatePhase.TRIAL:
			return `Trying ${target || s.currentVersion || 'the new version'}. It is kept once its checks pass; if they fail, the device goes back to the old version.`;
	}
	if (s.installedVersion) {
		return `Version ${s.installedVersion} is installed and starts at the next reboot.`;
	}
	if (s.availableVersion) {
		return s.downloaded
			? `Version ${s.availableVersion} is available and downloaded.`
			: `Version ${s.availableVersion} is available.`;
	}
	// The updater's own line, e.g. "up to date (2027.01.0; stable offers 2027.01.0)".
	if (!s.lastResult || s.lastResult.startsWith('up to date')) return 'Up to date.';
	return s.lastResult[0].toUpperCase() + s.lastResult.slice(1) + '.';
}

/** The version an install or reboot would move to: a waiting one, else an available one. */
export function pendingVersion(s: Pick<GetUpdateStatusResponse, 'installedVersion' | 'availableVersion'>): string {
	return s.availableVersion || s.installedVersion;
}

/** True if there is a version to install. */
export function canInstall(s: GetUpdateStatusResponse): boolean {
	return !s.developmentBuild && !isBusy(s.phase) && pendingVersion(s) !== '';
}

// ---- Following an install or reboot ----

export type WatchKind = 'install' | 'reboot';

export type Outcome =
	| { kind: 'updated'; version: string }
	| { kind: 'rolled-back'; version: string; target: string }
	| { kind: 'changed'; version: string; from: string }
	| { kind: 'restarted'; version: string }
	| { kind: 'failed'; error: string };

export type Watch = {
	kind: WatchKind;
	/** Running version when the request was made. */
	from: string;
	/** Version being installed; empty if none (a plain reboot). */
	target: string;
	startedMs: number;
	/** The updater was seen doing something. */
	sawBusy: boolean;
	/** The device was seen rebooting, on trial, or not answering. */
	sawDown: boolean;
	/** The server itself reported a reboot or a trial, rather than just going quiet. */
	sawReboot: boolean;
	/** Last phase the server reported. */
	lastPhase: OsUpdatePhase;
	/** The last poll got no answer. */
	unreachable: boolean;
	/** When the current outage began; zero if none. */
	downSinceMs: number;
	outcome?: Outcome;
};

export type Observation = { unreachable: true } | { status: GetUpdateStatusResponse };

/** Time after the request in which an idle updater is taken as not started yet. */
const GRACE_INSTALL_MS = 20_000;
const GRACE_REBOOT_MS = 60_000;
/** An outage this long gets a "taking longer" note. */
export const SLOW_OUTAGE_MS = 10 * 60_000;

export function startWatch(
	kind: WatchKind,
	status: Pick<GetUpdateStatusResponse, 'currentVersion' | 'installedVersion' | 'availableVersion'>,
	nowMs: number
): Watch {
	return {
		kind,
		from: status.currentVersion,
		// An install goes to the available version, a reboot to a waiting one.
		target: kind === 'install' ? pendingVersion(status) : status.installedVersion,
		startedMs: nowMs,
		sawBusy: false,
		sawDown: false,
		sawReboot: false,
		lastPhase: OsUpdatePhase.IDLE,
		unreachable: false,
		downSinceMs: 0
	};
}

/**
 * A watch for an update this page did not start (an automatic one), begun when
 * the device drops out in the middle of it. Undefined if the last phase seen
 * does not lead to a reboot.
 */
export function adoptWatch(s: GetUpdateStatusResponse, nowMs: number): Watch | undefined {
	switch (s.phase) {
		case OsUpdatePhase.INSTALLING:
		case OsUpdatePhase.REBOOTING:
			return {
				...startWatch('install', s, nowMs),
				target: s.targetVersion || pendingVersion(s),
				sawBusy: true,
				sawReboot: s.phase === OsUpdatePhase.REBOOTING,
				lastPhase: s.phase
			};
		case OsUpdatePhase.TRIAL:
			return {
				...startWatch('install', s, nowMs),
				from: '',
				target: s.targetVersion || s.currentVersion,
				sawBusy: true,
				sawDown: true,
				sawReboot: true,
				lastPhase: s.phase
			};
	}
	return undefined;
}

function conclude(w: Watch, current: string): Outcome {
	if (w.target) {
		if (current === w.target) return { kind: 'updated', version: current };
		// An empty "from" is a watch that began during the trial: leaving it for another version is a rollback.
		if (current === w.from || w.from === '') return { kind: 'rolled-back', version: current, target: w.target };
		return { kind: 'changed', version: current, from: w.from };
	}
	return current !== w.from
		? { kind: 'changed', version: current, from: w.from }
		: { kind: 'restarted', version: current };
}

/** Fold one poll result into the watch. A concluded watch is returned unchanged. */
export function observe(w: Watch, o: Observation, nowMs: number): Watch {
	if (w.outcome) return w;
	if ('unreachable' in o) {
		return { ...w, sawDown: true, unreachable: true, downSinceMs: w.downSinceMs || nowMs };
	}
	const s = o.status;
	const phase = s.phase;
	const rebooting = phase === OsUpdatePhase.REBOOTING || phase === OsUpdatePhase.TRIAL;
	const next: Watch = {
		...w,
		lastPhase: phase,
		unreachable: false,
		downSinceMs: 0,
		sawBusy: w.sawBusy || isBusy(phase),
		sawDown: w.sawDown || rebooting,
		sawReboot: w.sawReboot || rebooting
	};
	if (phase !== OsUpdatePhase.IDLE) return next;

	// An install can stall the device long enough to miss a poll. If it then
	// failed, the new version never ran, so this is not a rollback.
	if (w.kind === 'install' && !next.sawReboot && s.lastError && s.currentVersion === w.from) {
		return { ...next, outcome: { kind: 'failed', error: s.lastError } };
	}
	if (next.sawDown) return { ...next, outcome: conclude(next, s.currentVersion) };
	const stopped = s.lastError || s.lastResult;
	if (next.sawBusy) {
		// It worked and stopped without a reboot: it failed.
		return { ...next, outcome: { kind: 'failed', error: stopped || 'The update did not complete.' } };
	}
	const grace = w.kind === 'reboot' ? GRACE_REBOOT_MS : GRACE_INSTALL_MS;
	if (nowMs - w.startedMs > grace) {
		const error = w.kind === 'reboot' ? 'The device did not restart.' : stopped || 'The update did not start.';
		return { ...next, outcome: { kind: 'failed', error } };
	}
	return next;
}

export type WatchStage = 'starting' | 'busy' | 'rebooting' | 'trial' | 'done';

/** What to tell the user while following a request. */
export function watchStage(w: Watch): WatchStage {
	if (w.outcome) return 'done';
	const working =
		w.lastPhase === OsUpdatePhase.INSTALLING ||
		w.lastPhase === OsUpdatePhase.DOWNLOADING ||
		w.lastPhase === OsUpdatePhase.CHECKING;
	if (w.unreachable) return working ? 'busy' : 'rebooting';
	switch (w.lastPhase) {
		case OsUpdatePhase.REBOOTING:
			return 'rebooting';
		case OsUpdatePhase.TRIAL:
			return 'trial';
		case OsUpdatePhase.IDLE:
			// A reboot request is followed by silence; an install by a phase.
			return w.kind === 'reboot' ? 'rebooting' : 'starting';
	}
	return 'busy';
}

/** True when the outage has gone on longer than expected. */
export function outageIsLong(w: Watch, nowMs: number): boolean {
	return w.unreachable && w.downSinceMs > 0 && nowMs - w.downSinceMs > SLOW_OUTAGE_MS;
}

export type Message = { title: string; detail?: string; tone: 'info' | 'success' | 'warning' | 'error' };

/** The headline for a stage. */
export function stageMessage(w: Watch, long: boolean): Message {
	switch (watchStage(w)) {
		case 'rebooting':
			return {
				title: 'Rebooting...',
				detail: long
					? 'This is taking longer than usual. Still trying to reconnect.'
					: 'Woodhouse is unavailable for a few minutes. This page reconnects by itself.',
				tone: 'info'
			};
		case 'trial':
			return {
				title: 'Checking the new version...',
				detail: 'If its checks fail, the device reboots again and goes back to the old version.',
				tone: 'info'
			};
		case 'busy':
			return {
				title: w.unreachable ? 'Installing... the device is busy.' : 'Installing...',
				detail: 'It can stop answering for a while. This page keeps trying.',
				tone: 'info'
			};
		case 'starting':
			return { title: 'Starting...', tone: 'info' };
	}
	return { title: '', tone: 'info' };
}

/** The headline and detail for a concluded watch. */
export function outcomeMessage(o: Outcome, reason?: string): Message {
	switch (o.kind) {
		case 'updated':
			return { title: `Now running version ${o.version}.`, tone: 'success' };
		case 'rolled-back':
			return {
				title: `Version ${o.target} did not work out. Back on version ${o.version}.`,
				detail: reason || undefined,
				tone: 'error'
			};
		case 'changed':
			return { title: `Now running version ${o.version}.`, detail: `It was ${o.from} before.`, tone: 'success' };
		case 'restarted':
			return { title: `Back up on version ${o.version}.`, tone: 'success' };
		case 'failed':
			return { title: 'The update did not complete.', detail: o.error, tone: 'error' };
	}
}

/** True if the outcome means the device runs different software than before. */
export function versionChanged(o: Outcome): boolean {
	return o.kind === 'updated' || o.kind === 'changed';
}
