import { describe, expect, it } from 'vitest';

import { logoutRequest } from './logoutRequest';

describe('logoutRequest', () => {
  it('survives the reload that follows sign-out and never follows a redirect', () => {
    expect(logoutRequest('Bearer t')).toEqual({
      method: 'POST',
      headers: { 'X-Obzly-Session': 'cookie', Authorization: 'Bearer t' },
      credentials: 'include',
      keepalive: true,
      redirect: 'error',
    });
  });

  it('still ends the cookie session when no access token is held', () => {
    expect(logoutRequest(undefined).headers).toEqual({ 'X-Obzly-Session': 'cookie' });
  });
});
