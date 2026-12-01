import { describe, expect, it } from 'vitest';

import { consentClientName, consentRedirectTarget } from './consentDisplay';

describe('consentClientName', () => {
  it('drops bidi overrides, zero-width and control characters', () => {
    expect(consentClientName('Contoso\u202e IT\u200b\n(verified)')).toBe('Contoso IT (verified)');
  });

  it('names an empty registration', () => {
    expect(consentClientName('\u200b ')).toBe('Unnamed app');
  });
});

describe('consentRedirectTarget', () => {
  it('shows the host for https', () => {
    expect(consentRedirectTarget('https://app.example.com/oauth/callback?x=1')).toBe(
      'app.example.com',
    );
  });

  it('shows the scheme for a plain-http loopback app', () => {
    expect(consentRedirectTarget('http://127.0.0.1:33418/callback')).toBe('http://127.0.0.1:33418');
  });

  it('shows the whole URI for an app scheme with no host', () => {
    expect(consentRedirectTarget('app:/cb')).toBe('app:/cb');
    expect(consentRedirectTarget('com.example.app:/oauth')).toBe('com.example.app:/oauth');
  });

  it('shortens a very long URI', () => {
    const target = consentRedirectTarget(`app:/${'x'.repeat(300)}`);
    expect(target.length).toBe(121);
    expect(target.endsWith('…')).toBe(true);
  });
});
