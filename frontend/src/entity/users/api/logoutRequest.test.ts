import { describe, expect, it } from 'vitest';

import { logoutRequest } from './logoutRequest';

describe('logoutRequest', () => {
  it('survives the reload that follows sign-out and never follows a redirect', () => {
    expect(logoutRequest('Bearer t')).toEqual({
      method: 'POST',
      headers: { Authorization: 'Bearer t' },
      keepalive: true,
      redirect: 'error',
    });
  });
});
