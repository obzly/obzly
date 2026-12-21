// Browser sessions: a short access token in memory, renewed with the refresh
// token the server keeps in an HttpOnly cookie. Refreshes happen on page load,
// a minute before the token expires, and once after a 401.
import { getApplicationServer } from '../../constants';
import { accessTokenHelper } from './accessTokenHelper';
import { SESSION_MODE, SESSION_MODE_HEADER, refreshDelayMs, tokenExpiry } from './sessionTiming';

export { SESSION_MODE, SESSION_MODE_HEADER };

const LOCK_NAME = 'obzly-session-refresh';
const CHANNEL_NAME = 'obzly-session';

export type RefreshResult = 'ok' | 'signed-out' | 'unavailable';

let inFlight: Promise<RefreshResult> | undefined;
let timer: ReturnType<typeof setTimeout> | undefined;

const callRefresh = async (): Promise<RefreshResult> => {
  // A token kept by a version before browser sessions is exchanged once.
  const legacy = accessTokenHelper.getLegacyToken();
  const headers: Record<string, string> = { [SESSION_MODE_HEADER]: SESSION_MODE };
  if (legacy) headers.Authorization = legacy;

  let response: Response;
  try {
    response = await fetch(`${getApplicationServer()}/api/v1/users/session/refresh`, {
      method: 'POST',
      headers,
      credentials: 'include',
      cache: 'no-store',
      redirect: 'error',
    });
  } catch {
    return 'unavailable';
  }
  if (response.status === 401 || response.status === 403) {
    accessTokenHelper.removeLegacyToken();
    return 'signed-out';
  }
  if (!response.ok) return 'unavailable';

  const body = (await response.json()) as { token?: string; userId?: string };
  if (!body.token) return 'signed-out';
  accessTokenHelper.removeLegacyToken();
  accessTokenHelper.saveAccessToken(body.token);
  if (body.userId) accessTokenHelper.saveUserId(body.userId);
  return 'ok';
};

/** Renews the access token. Tabs take turns (Web Locks), since each refresh replaces
 * the shared cookie and a replaced one presented again ends the session. */
export const refreshSession = (): Promise<RefreshResult> => {
  if (!inFlight) {
    const run = () => callRefresh();
    const locks = typeof navigator !== 'undefined' ? navigator.locks : undefined;
    inFlight = (locks ? locks.request(LOCK_NAME, run) : run()).finally(() => {
      inFlight = undefined;
    });
  }
  return inFlight;
};

const schedule = (token: string | undefined) => {
  if (timer) clearTimeout(timer);
  timer = undefined;
  const exp = token ? tokenExpiry(token) : undefined;
  if (!exp) return;
  timer = setTimeout(
    () => {
      void refreshSession();
    },
    refreshDelayMs(exp, Date.now()),
  );
};

accessTokenHelper.onTokenChange(schedule);

const channel =
  typeof BroadcastChannel !== 'undefined' ? new BroadcastChannel(CHANNEL_NAME) : undefined;

/** Tells other tabs this browser signed out, so they drop their in-memory token too. */
export const announceSignOut = () => channel?.postMessage('signed-out');

/** Runs when another tab signed out. */
export const onSignOutElsewhere = (listener: () => void) => {
  channel?.addEventListener('message', (event: MessageEvent) => {
    if (event.data === 'signed-out') listener();
  });
};
