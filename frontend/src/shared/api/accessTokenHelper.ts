import { clearUserStorage } from './userStorage';

// Before v1.3.5 the session token lived here; a token found under it is
// exchanged once for a browser session and removed (see session.ts).
const LEGACY_TOKEN_KEY = 'obzly_user_token';
const AUTHORIED_USER_ID_KEY = 'obzly_user_id';

// The access token is kept in memory only, so an injected script can't read a
// long-lived credential from storage; the refresh cookie (HttpOnly) restores it
// after a reload.
let accessToken: string | undefined;
const tokenListeners: ((token: string | undefined) => void)[] = [];

const notify = () => tokenListeners.forEach((listener) => listener(accessToken));

export const accessTokenHelper = {
  saveAccessToken: (token: string) => {
    accessToken = token;
    notify();
  },

  getAccessToken: (): string | undefined => accessToken,

  cleanAccessToken: () => {
    accessToken = undefined;
    notify();
    if (typeof localStorage === 'undefined') {
      return;
    }
    localStorage.removeItem(LEGACY_TOKEN_KEY);
    // Sign-out and an expired session both end here.
    clearUserStorage(localStorage);
  },

  /** Called with every new (or cleared) token; session.ts schedules the next refresh. */
  onTokenChange: (listener: (token: string | undefined) => void) => {
    tokenListeners.push(listener);
  },

  getLegacyToken: (): string | undefined => {
    if (typeof localStorage === 'undefined') {
      return;
    }
    return localStorage.getItem(LEGACY_TOKEN_KEY) || undefined;
  },

  removeLegacyToken: () => {
    if (typeof localStorage === 'undefined') {
      return;
    }
    localStorage.removeItem(LEGACY_TOKEN_KEY);
  },

  saveUserId: (id: string) => {
    if (typeof localStorage === 'undefined') {
      return;
    }

    localStorage.setItem(AUTHORIED_USER_ID_KEY, id);
  },

  getUserId: (): string | undefined => {
    if (typeof localStorage === 'undefined') {
      return;
    }

    return localStorage.getItem(AUTHORIED_USER_ID_KEY) || undefined;
  },
};
