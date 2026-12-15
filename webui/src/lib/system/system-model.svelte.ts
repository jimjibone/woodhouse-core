// State and polling for the System page.
import { toast } from 'svelte-sonner';
import { OsUpdatePhase } from '$lib/api/v2/clients/system_service_pb';
import type {
	GetSystemInfoResponse,
	GetUpdateStatusResponse,
	GetUpdateWindowResponse,
	GetWifiStatusResponse,
	UpdateReport
} from '$lib/api/v2/clients/system_service_pb';
import { errorMessage } from '$lib/stores/install-client';
import { CALL_OPTIONS, SystemServiceClient as api, isNotOnOS, isUnreachable } from '$lib/stores/system-client';
import { SLOW_POLL_MS, adoptWatch, isBusy, observe, pollDelay, startWatch, type Watch } from './update-state';
import { reportFor, stageText } from './info';

// How long after a button press the status is polled quickly.
const BOOST_MS = 30_000;

export type Mode = 'loading' | 'os' | 'no-os';

export class SystemModel {
	/** "no-os" when core is not on woodhouse-os: only the window works. */
	mode = $state<Mode>('loading');
	status = $state<GetUpdateStatusResponse | undefined>(undefined);
	info = $state<GetSystemInfoResponse | undefined>(undefined);
	wifi = $state<GetWifiStatusResponse | undefined>(undefined);
	reports = $state<UpdateReport[] | undefined>(undefined);
	window = $state<GetUpdateWindowResponse | undefined>(undefined);

	/** The last status poll got no answer. */
	unreachable = $state(false);
	/** The last status failure (an outage or a real error); empty after a good poll. */
	statusError = $state('');
	/** A failure loading the read-only cards. */
	detailError = $state('');
	windowError = $state('');
	/** The failure of the last button press. */
	actionError = $state('');
	/** Which button is waiting for the server: check, install, reboot or policy. */
	busy = $state('');
	/** The install or reboot being followed, and then its outcome. */
	watch = $state<Watch | undefined>(undefined);
	/** Why an update was rolled back, from the device's report. */
	rollbackReason = $state('');
	/** True once the page has been told to offer a reload. */
	reloadOffered = $state(false);
	refreshing = $state(false);

	private running = false;
	private timer: ReturnType<typeof setTimeout> | undefined;
	private boostUntil = 0;
	private lastDetails = 0;
	private inflight = false;
	private again = false;
	private lastPhase: OsUpdatePhase | undefined;

	/** Start polling. Safe to call twice. */
	start() {
		if (this.running) return;
		this.running = true;
		document.addEventListener('visibilitychange', this.onVisibility);
		this.loadWindow();
		this.tick();
	}

	/** Stop polling: the page was left. */
	stop() {
		this.running = false;
		clearTimeout(this.timer);
		document.removeEventListener('visibilitychange', this.onVisibility);
	}

	private onVisibility = () => {
		if (document.hidden) {
			clearTimeout(this.timer);
		} else if (this.running) {
			clearTimeout(this.timer);
			this.tick();
		}
	};

	private schedule() {
		clearTimeout(this.timer);
		if (!this.running || document.hidden || this.mode === 'no-os') return;
		const delay = pollDelay({
			watching: this.watch !== undefined && this.watch.outcome === undefined,
			boosted: Date.now() < this.boostUntil,
			unreachable: this.unreachable,
			phase: this.status?.phase
		});
		this.timer = setTimeout(() => this.tick(), delay);
	}

	/** Poll now; a poll already running is followed by another one. */
	async tick() {
		if (!this.running) return;
		clearTimeout(this.timer);
		if (this.inflight) {
			this.again = true;
			return;
		}
		this.inflight = true;
		try {
			await this.pollStatus();
			if (this.mode === 'os' && !this.unreachable && Date.now() - this.lastDetails >= SLOW_POLL_MS) {
				await this.loadDetails();
			} else if (this.mode === 'no-os' && Date.now() - this.lastDetails >= SLOW_POLL_MS) {
				this.lastDetails = Date.now();
				await this.loadWindow();
			}
		} finally {
			this.inflight = false;
		}
		if (this.again) {
			this.again = false;
			this.tick();
			return;
		}
		this.schedule();
	}

	private async pollStatus() {
		const now = Date.now();
		try {
			const s = await api.getUpdateStatus({}, CALL_OPTIONS);
			this.mode = 'os';
			this.status = s;
			this.unreachable = false;
			this.statusError = '';
			const before = this.watch?.outcome;
			if (this.watch) this.watch = observe(this.watch, { status: s }, now);
			const idleNow = s.phase === OsUpdatePhase.IDLE;
			const wasBusy = this.lastPhase !== undefined && this.lastPhase !== OsUpdatePhase.IDLE;
			this.lastPhase = s.phase;
			if (this.watch?.outcome && !before) {
				await this.onConcluded(this.watch);
			} else if (idleNow && wasBusy) {
				// A check or download just ended: refresh the cards.
				await this.loadDetails();
			}
		} catch (err) {
			if (isNotOnOS(err)) {
				this.mode = 'no-os';
				this.unreachable = false;
				this.statusError = '';
			} else if (isUnreachable(err)) {
				this.unreachable = true;
				this.statusError = errorMessage(err);
				// An automatic update that drops out mid-way is followed too.
				if (!this.watch && this.status) this.watch = adoptWatch(this.status, now);
				if (this.watch) this.watch = observe(this.watch, { unreachable: true }, now);
			} else {
				this.unreachable = false;
				this.statusError = errorMessage(err);
			}
		}
	}

	private async onConcluded(w: Watch) {
		await this.loadDetails();
		const o = w.outcome;
		if (!o) return;
		if (o.kind === 'rolled-back') {
			const r = reportFor(this.reports, o.target);
			this.rollbackReason = r ? r.reason || stageText(r.stage) : '';
		}
		// The OS update may have brought a newer web interface too.
		if (o.kind === 'updated' || o.kind === 'changed') this.reloadOffered = true;
	}

	/** Reload the cards that do not change quickly. */
	async loadDetails() {
		this.lastDetails = Date.now();
		const [info, wifi, reports, win] = await Promise.allSettled([
			api.getSystemInfo({}, CALL_OPTIONS),
			api.getWifiStatus({}, CALL_OPTIONS),
			api.getUpdateReports({}, CALL_OPTIONS),
			api.getUpdateWindow({}, CALL_OPTIONS)
		]);
		let detailError = '';
		const note = (r: PromiseRejectedResult) => {
			if (isNotOnOS(r.reason)) {
				this.mode = 'no-os';
			} else if (!detailError) {
				detailError = errorMessage(r.reason);
			}
		};
		if (info.status === 'fulfilled') this.info = info.value;
		else note(info);
		if (wifi.status === 'fulfilled') this.wifi = wifi.value;
		else note(wifi);
		if (reports.status === 'fulfilled') this.reports = reports.value.reports;
		else note(reports);
		if (win.status === 'fulfilled') {
			this.window = win.value;
			this.windowError = '';
		} else if (!isNotOnOS(win.reason)) {
			this.windowError = errorMessage(win.reason);
		}
		this.detailError = detailError;
	}

	/** Only the window: all that a core outside woodhouse-os has. */
	async loadWindow() {
		try {
			this.window = await api.getUpdateWindow({}, CALL_OPTIONS);
			this.windowError = '';
		} catch (err) {
			this.windowError = errorMessage(err);
		}
	}

	/** The Refresh button. */
	async refresh() {
		this.refreshing = true;
		try {
			await this.pollStatus();
			if (this.mode === 'no-os') await this.loadWindow();
			else await this.loadDetails();
			this.schedule();
		} finally {
			this.refreshing = false;
		}
	}

	private boost() {
		this.boostUntil = Date.now() + BOOST_MS;
		this.tick();
	}

	/** Look for a new version now. */
	async check() {
		this.actionError = '';
		this.busy = 'check';
		try {
			await api.checkForUpdate({}, CALL_OPTIONS);
			this.boost();
		} catch (err) {
			this.actionError = errorMessage(err);
		} finally {
			this.busy = '';
		}
	}

	/** Install the available or waiting version and reboot. */
	async install() {
		const s = this.status;
		if (!s) return false;
		return this.begin('install', () => api.installUpdate({}), s);
	}

	/** Reboot, which also starts a waiting version. */
	async reboot() {
		const s = this.status;
		if (!s) return false;
		return this.begin('reboot', () => api.reboot({}), s);
	}

	// The call may be cut off by the very reboot it asks for. A dropped
	// connection therefore counts as started; anything else the server says
	// (such as FAILED_PRECONDITION) is shown as it is.
	private async begin(kind: 'install' | 'reboot', call: () => Promise<unknown>, s: GetUpdateStatusResponse) {
		this.actionError = '';
		this.busy = kind;
		let started = false;
		try {
			await call();
			started = true;
		} catch (err) {
			if (isUnreachable(err)) started = true;
			else this.actionError = errorMessage(err);
		} finally {
			this.busy = '';
		}
		if (started) {
			this.rollbackReason = '';
			this.reloadOffered = false;
			this.watch = startWatch(kind, s, Date.now());
			this.boost();
		}
		return started;
	}

	/** Turn automatic updates on or off. */
	async setAuto(auto: boolean) {
		this.actionError = '';
		this.busy = 'policy';
		try {
			await api.setUpdatePolicy({ auto }, CALL_OPTIONS);
			await this.pollStatus();
		} catch (err) {
			toast.error('Could not change automatic updates', { description: errorMessage(err) });
		} finally {
			this.busy = '';
		}
	}

	/** Save the window. Throws the server's error. */
	async saveWindow(w: { startMinute: number; endMinute: number; timeZone: string }) {
		const res = await api.setUpdateWindow({ window: w }, CALL_OPTIONS);
		if (res.current) this.window = res.current;
	}

	/** Dismiss the outcome of an install or reboot. */
	dismissWatch() {
		this.watch = undefined;
		this.rollbackReason = '';
		this.reloadOffered = false;
	}

	get busyOS(): boolean {
		return this.status !== undefined && isBusy(this.status.phase);
	}
}
