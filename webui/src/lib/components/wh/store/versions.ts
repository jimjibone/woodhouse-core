import type { CatalogueVersion } from '$lib/api/v2/clients/install_service_pb';

/** True for a version that can be installed on this core. */
export const isUsable = (v: CatalogueVersion): boolean => v.compatible && !v.revoked;

/**
 * The newest usable version: the newest stable one (no "-" prerelease part),
 * or the newest usable one when there is no stable one. This mirrors core's
 * default; the install dialog still sends the version explicitly so what it
 * showed is what is installed.
 */
export function newestCompatible(versions: CatalogueVersion[]): CatalogueVersion | undefined {
	const usable = versions.filter(isUsable);
	const newest = (list: CatalogueVersion[]) =>
		list.reduce<CatalogueVersion | undefined>(
			(best, v) => (best === undefined || v.publishedMs > best.publishedMs ? v : best),
			undefined
		);
	return newest(usable.filter((v) => !v.version.includes('-'))) ?? newest(usable);
}
