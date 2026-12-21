import { type ComponentType, type LazyExoticComponent, lazy } from 'react';

const RELOAD_AT_KEY = 'obzly_chunk_reload_at';
// One reload per window: a second failure soon after is a real outage, not a stale page.
const RELOAD_WINDOW_MS = 30_000;

/**
 * After a deploy, a page still running the old index.html asks for chunks that
 * no longer exist. Reload once to pick up the new build; returns false when a
 * reload was already tried, so the caller shows the error instead of looping.
 */
export const reloadOnceForNewBuild = (
  storage: Pick<Storage, 'getItem' | 'setItem'> = sessionStorage,
  reload: () => void = () => window.location.reload(),
  now: number = Date.now(),
): boolean => {
  let last: number;
  try {
    last = Number(storage.getItem(RELOAD_AT_KEY)) || 0;
  } catch {
    // Storage blocked: reloading could loop, so don't.
    return false;
  }
  if (now - last < RELOAD_WINDOW_MS) return false;
  try {
    storage.setItem(RELOAD_AT_KEY, String(now));
  } catch {
    return false;
  }
  reload();
  return true;
};

/** Retries a failed import once by reloading the page; rethrows if that was already tried. */
export const importWithReload = <T>(
  load: () => Promise<T>,
  reloadOnce: () => boolean = reloadOnceForNewBuild,
): Promise<T> =>
  load().catch((error: unknown) => {
    // Never settles: the page is going away.
    if (reloadOnce()) return new Promise<T>(() => {});
    throw error;
  });

/** React.lazy for a named export, with the reload-once retry. */
export const lazyNamed = <
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- same bound as React.lazy
  M extends Record<K, ComponentType<any>>,
  K extends keyof M,
>(
  load: () => Promise<M>,
  name: K,
): LazyExoticComponent<M[K]> =>
  lazy(() => importWithReload(load).then((module) => ({ default: module[name] })));

/** Vite reports failed preloads (CSS, shared chunks) with this event. */
export const installChunkReloadHandler = (): void => {
  window.addEventListener('vite:preloadError', (event) => {
    if (reloadOnceForNewBuild()) event.preventDefault();
  });
};
