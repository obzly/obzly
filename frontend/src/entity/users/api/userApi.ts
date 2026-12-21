import { getApiBase, getApplicationServer } from '../../../constants';
import RequestOptions from '../../../shared/api/RequestOptions';
import { accessTokenHelper } from '../../../shared/api/accessTokenHelper';
import { apiHelper } from '../../../shared/api/apiHelper';
import { announceSignOut, refreshSession } from '../../../shared/api/session';
import type { ChangePasswordRequest } from '../model/ChangePasswordRequest';
import type { InviteUserRequest } from '../model/InviteUserRequest';
import type { InviteUserResponse } from '../model/InviteUserResponse';
import type { IsAdminHasPasswordResponse } from '../model/IsAdminHasPasswordResponse';
import type { OAuthCallbackRequest } from '../model/OAuthCallbackRequest';
import type { OAuthCallbackResponse } from '../model/OAuthCallbackResponse';
import type { SetAdminPasswordRequest } from '../model/SetAdminPasswordRequest';
import type { SignInRequest } from '../model/SignInRequest';
import type { SignInResponse } from '../model/SignInResponse';
import type { SignUpRequest } from '../model/SignUpRequest';
import type { UIPreferences } from '../model/UIPreferences';
import type { UpdateUserInfoRequest } from '../model/UpdateUserInfoRequest';
import type { UserProfile } from '../model/UserProfile';
import { logoutRequest } from './logoutRequest';

const listeners: (() => void)[] = [];

interface SessionRenewal {
  message: string;
  token?: string;
  userId?: string;
}

const saveAuthorizedData = (accessToken: string, userId: string) => {
  accessTokenHelper.saveAccessToken(accessToken);
  accessTokenHelper.saveUserId(userId);
};

const keepRenewedSession = (response: SessionRenewal): SessionRenewal => {
  if (response.token && response.userId) {
    saveAuthorizedData(response.token, response.userId);
  }
  return response;
};

const notifyAuthListeners = () => {
  for (const listener of listeners) {
    listener();
  }
};

export const userApi = {
  async signUp(signUpRequest: SignUpRequest) {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(signUpRequest));
    return apiHelper.fetchPostRaw(`${getApplicationServer()}/api/v1/users/signup`, requestOptions);
  },

  async signIn(signInRequest: SignInRequest): Promise<SignInResponse> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(signInRequest));

    return apiHelper
      .fetchPostJson(`${getApplicationServer()}/api/v1/users/signin`, requestOptions)
      .then((response: unknown): SignInResponse => {
        const typedResponse = response as SignInResponse;
        if (typedResponse.token && typedResponse.userId) {
          saveAuthorizedData(typedResponse.token, typedResponse.userId);
          notifyAuthListeners();
        }
        return typedResponse;
      });
  },

  async isAnyUserExists(): Promise<boolean> {
    const requestOptions: RequestOptions = new RequestOptions();
    return apiHelper
      .fetchGetJson(
        `${getApplicationServer()}/api/v1/users/is-any-user-exist`,
        requestOptions,
        true,
      )
      .then((response: unknown) => {
        const typedResponse = response as { isExist: boolean };
        return typedResponse.isExist;
      });
  },

  async isAdminHasPassword(): Promise<IsAdminHasPasswordResponse> {
    const requestOptions: RequestOptions = new RequestOptions();
    return apiHelper.fetchGetJson(
      `${getApplicationServer()}/api/v1/users/admin/has-password`,
      requestOptions,
    );
  },

  async setAdminPassword(request: SetAdminPasswordRequest): Promise<{ message: string }> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(request));
    return apiHelper.fetchPostJson(
      `${getApplicationServer()}/api/v1/users/admin/set-password`,
      requestOptions,
    );
  },

  // The change ends every session; the answer carries a new one for this browser.
  async changePassword(request: ChangePasswordRequest): Promise<SessionRenewal> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(request));
    return apiHelper
      .fetchPutJson<SessionRenewal>(
        `${getApplicationServer()}/api/v1/users/change-password`,
        requestOptions,
      )
      .then(keepRenewedSession);
  },

  async inviteUser(request: InviteUserRequest): Promise<InviteUserResponse> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(request));
    return apiHelper.fetchPostJson(`${getApplicationServer()}/api/v1/users/invite`, requestOptions);
  },

  // The caller's own account on this deployment (central on a control plane).
  async getCurrentUser(): Promise<UserProfile> {
    const requestOptions: RequestOptions = new RequestOptions();
    return apiHelper.fetchGetJson(`${getApplicationServer()}/api/v1/users/me`, requestOptions);
  },

  // The caller's account on the selected Site, whose role project-scoped
  // permission checks use.
  async getSiteUser(): Promise<UserProfile> {
    const requestOptions: RequestOptions = new RequestOptions();
    return apiHelper.fetchGetJson(`${getApiBase()}/users/me`, requestOptions);
  },

  // An email change ends every other session and renews this one.
  async updateUserInfo(request: UpdateUserInfoRequest): Promise<SessionRenewal> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(request));
    return apiHelper
      .fetchPutJson<SessionRenewal>(`${getApplicationServer()}/api/v1/users/me`, requestOptions)
      .then(keepRenewedSession);
  },

  // Ends every session of this account, in this browser too.
  async logoutEverywhere(): Promise<void> {
    await apiHelper.fetchPostJson(
      `${getApplicationServer()}/api/v1/users/logout-all`,
      new RequestOptions(),
    );
    accessTokenHelper.cleanAccessToken();
    announceSignOut();
  },

  // Restores the session after a page load from the refresh cookie (or a token
  // an older version kept in localStorage).
  restoreSession: refreshSession,

  // Saves the caller's own preferences to their profile (central on a control plane).
  async updatePreferences(preferences: UIPreferences): Promise<UIPreferences> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(preferences));
    return apiHelper.fetchPutJson(
      `${getApplicationServer()}/api/v1/users/me/preferences`,
      requestOptions,
    );
  },

  // A server-signed CSRF token for the authorize URL's state param.
  async generateOAuthState(provider: 'github' | 'google'): Promise<string> {
    const response = await apiHelper.fetchGetJson<{ state: string }>(
      `${getApplicationServer()}/api/v1/auth/oauth/state?provider=${provider}`,
      new RequestOptions(),
    );
    return response.state;
  },

  async handleGitHubOAuth(request: OAuthCallbackRequest): Promise<OAuthCallbackResponse> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(request));

    return apiHelper
      .fetchPostJson(`${getApplicationServer()}/api/v1/auth/github/callback`, requestOptions)
      .then((response: unknown): OAuthCallbackResponse => {
        const typedResponse = response as OAuthCallbackResponse;
        if (typedResponse.token && typedResponse.userId) {
          saveAuthorizedData(typedResponse.token, typedResponse.userId);
          notifyAuthListeners();
        }
        return typedResponse;
      });
  },

  async handleGoogleOAuth(request: OAuthCallbackRequest): Promise<OAuthCallbackResponse> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(request));

    return apiHelper
      .fetchPostJson(`${getApplicationServer()}/api/v1/auth/google/callback`, requestOptions)
      .then((response: unknown): OAuthCallbackResponse => {
        const typedResponse = response as OAuthCallbackResponse;
        if (typedResponse.token && typedResponse.userId) {
          saveAuthorizedData(typedResponse.token, typedResponse.userId);
          notifyAuthListeners();
        }
        return typedResponse;
      });
  },

  isAuthorized: (): boolean => !!accessTokenHelper.getAccessToken(),

  // Clears the token and the user's local data synchronously (callers reload right
  // after), then revokes the token server-side so a leaked copy stops working.
  logout: () => {
    const token = accessTokenHelper.getAccessToken();
    accessTokenHelper.cleanAccessToken();
    announceSignOut();
    // Plain fetch: apiHelper would read the already-cleared token. Always sent:
    // it also ends the refresh cookie's session.
    fetch(`${getApplicationServer()}/api/v1/users/session/end`, logoutRequest(token)).catch(() => {
      // best-effort - see doc comment above
    });
  },

  addAuthListener: (listener: () => void) => {
    listeners.push(listener);
  },

  removeAuthListener: (listener: () => void) => {
    listeners.splice(listeners.indexOf(listener), 1);
  },

  notifyAuthListeners: (): void => {
    for (const listener of listeners) {
      listener();
    }
  },

  saveAuthorizedData,
};
