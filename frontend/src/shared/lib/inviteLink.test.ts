import { describe, expect, it } from 'vitest';

import { buildInviteLink, readInviteParams } from './inviteLink';

describe('invite links', () => {
  it('puts the token in the fragment, never the query', () => {
    const link = buildInviteLink('https://obzly.example.com', 'pat+1@example.com', 'a+b/c');
    const url = new URL(link);
    expect(url.search).toBe('');
    expect(readInviteParams(url.hash, url.search)).toEqual({
      inviteToken: 'a+b/c',
      inviteEmail: 'pat+1@example.com',
    });
  });

  it('still reads links that carry the token in the query', () => {
    expect(readInviteParams('', '?invite=abc&email=pat%40example.com')).toEqual({
      inviteToken: 'abc',
      inviteEmail: 'pat@example.com',
    });
  });

  it('reads nothing from a plain address', () => {
    expect(readInviteParams('', '')).toEqual({ inviteToken: undefined, inviteEmail: undefined });
  });
});
