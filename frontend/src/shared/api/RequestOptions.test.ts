import { describe, expect, it } from 'vitest';

import RequestOptions from './RequestOptions';

describe('RequestOptions', () => {
  it('never follows a redirect with the Authorization header', () => {
    const init = new RequestOptions()
      .setMethod('POST')
      .addHeader('Authorization', 'Bearer t')
      .toRequestInit();

    expect(init.redirect).toBe('error');
  });
});
