import { describe, expect, it } from 'vitest';

import { refreshDelayMs, tokenExpiry } from './sessionTiming';

const jwt = (payload: object) =>
  `e30.${btoa(JSON.stringify(payload)).replace(/=+$/, '').replace(/\+/g, '-').replace(/\//g, '_')}.sig`;

describe('session refresh timing', () => {
  it('reads the expiry from an access token', () => {
    expect(tokenExpiry(jwt({ exp: 1_900_000_000 }))).toBe(1_900_000_000);
    expect(tokenExpiry('not-a-jwt')).toBeUndefined();
  });

  it('refreshes a minute before expiry, never sooner than in 5 seconds', () => {
    const now = 1_000_000_000_000;
    expect(refreshDelayMs(now / 1000 + 15 * 60, now)).toBe(14 * 60 * 1000);
    expect(refreshDelayMs(now / 1000 + 10, now)).toBe(5000);
  });
});
