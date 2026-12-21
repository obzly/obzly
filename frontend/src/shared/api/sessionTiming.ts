// Dependency-free parts of session.ts, so they load in unit tests.

/** Sent on every API call: sign-ins answer with a browser session, and the refresh
 * endpoint requires it (a cross-site form can't set a header). */
export const SESSION_MODE_HEADER = 'X-Obzly-Session';
export const SESSION_MODE = 'cookie';

const REFRESH_BEFORE_EXPIRY_MS = 60_000;
const MIN_REFRESH_DELAY_MS = 5_000;

/** Seconds since the epoch at which a JWT expires, or undefined. */
export const tokenExpiry = (token: string): number | undefined => {
  try {
    const payload = token.split('.')[1];
    const json = JSON.parse(atob(payload.replace(/-/g, '+').replace(/_/g, '/'))) as {
      exp?: number;
    };
    return typeof json.exp === 'number' ? json.exp : undefined;
  } catch {
    return undefined;
  }
};

/** How long to wait before refreshing a token that expires at expSeconds. */
export const refreshDelayMs = (expSeconds: number, nowMs: number): number =>
  Math.max(MIN_REFRESH_DELAY_MS, expSeconds * 1000 - nowMs - REFRESH_BEFORE_EXPIRY_MS);
