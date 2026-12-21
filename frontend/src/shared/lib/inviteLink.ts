// The invite token rides in the URL fragment: browsers never send a fragment to
// a server, so it stays out of access logs, proxies and Referer headers.
export const buildInviteLink = (origin: string, email: string, token: string): string =>
  `${origin}/#invite=${encodeURIComponent(token)}&email=${encodeURIComponent(email)}`;

export interface InviteParams {
  inviteToken?: string;
  inviteEmail?: string;
}

// Reads the fragment first, then the query, which links from before v1.3.5 used.
export const readInviteParams = (hash: string, search: string): InviteParams => {
  const fromHash = new URLSearchParams(hash.replace(/^#/, ''));
  const fromQuery = new URLSearchParams(search);
  const source = fromHash.get('invite') ? fromHash : fromQuery;
  return {
    inviteToken: source.get('invite') || undefined,
    inviteEmail: source.get('email') || undefined,
  };
};
