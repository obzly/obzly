import { describe, expect, it } from 'vitest';

import { remediationLink } from './remediationLink';

describe('remediationLink', () => {
  it('keeps an https link and names its host', () => {
    expect(remediationLink('https://docs.example.com/securityhub/latest/s3-1')).toEqual({
      href: 'https://docs.example.com/securityhub/latest/s3-1',
      host: 'docs.example.com',
    });
  });

  it.each([
    'http://console.example.com/signin',
    'javascript:alert(1)',
    'data:text/html,<b>x</b>',
    '//console.example.com/signin',
    'not a url',
    '',
    undefined,
  ])('drops %s', (raw) => {
    expect(remediationLink(raw)).toBeUndefined();
  });
});
