import { SESSION_MODE, SESSION_MODE_HEADER } from '../../../shared/api/sessionTiming';

// keepalive lets the revocation finish although every caller reloads the page right
// away; without it the browser may cancel it and the token stays valid. The
// session header and credentials end the refresh cookie's session as well.
export const logoutRequest = (token: string | undefined): RequestInit => ({
  method: 'POST',
  headers: {
    [SESSION_MODE_HEADER]: SESSION_MODE,
    ...(token ? { Authorization: token } : {}),
  },
  credentials: 'include',
  keepalive: true,
  redirect: 'error',
});
