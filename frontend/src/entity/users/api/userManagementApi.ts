import { getApplicationServer } from '../../../constants';
import RequestOptions from '../../../shared/api/RequestOptions';
import { apiHelper } from '../../../shared/api/apiHelper';
import type { ChangeUserRoleRequest } from '../model/ChangeUserRoleRequest';
import type { ListUsersRequest } from '../model/ListUsersRequest';
import type { ListUsersResponse } from '../model/ListUsersResponse';
import type { UserDetail } from '../model/UserDetail';
import type { UserProfile } from '../model/UserProfile';
import type { UsersSummary } from '../model/UsersSummary';

export const userManagementApi = {
  async getUsers(request?: ListUsersRequest): Promise<ListUsersResponse> {
    const requestOptions: RequestOptions = new RequestOptions();

    let url = `${getApplicationServer()}/api/v1/users`;
    const params = new URLSearchParams();

    if (request?.limit) {
      params.append('limit', request.limit.toString());
    }
    if (request?.offset) {
      params.append('offset', request.offset.toString());
    }
    if (request?.beforeDate) {
      params.append('beforeDate', request.beforeDate);
    }
    if (request?.query) {
      params.append('query', request.query);
    }
    for (const key of ['role', 'mfa', 'status', 'activity'] as const) {
      const value = request?.[key];
      if (value) {
        params.append(key, value);
      }
    }

    if (params.toString()) {
      url += `?${params.toString()}`;
    }

    return apiHelper.fetchGetJson(url, requestOptions);
  },

  /** Headline counts for the Users page (admins). */
  async getUsersSummary(): Promise<UsersSummary> {
    return apiHelper.fetchGetJson(
      `${getApplicationServer()}/api/v1/users/summary`,
      new RequestOptions(),
    );
  },

  /** Sign-in methods, organizations and access for the side panel (admins). */
  async getUserDetail(userId: string): Promise<UserDetail> {
    return apiHelper.fetchGetJson(
      `${getApplicationServer()}/api/v1/users/${userId}/detail`,
      new RequestOptions(),
    );
  },

  async getUserProfile(userId: string): Promise<UserProfile> {
    const requestOptions: RequestOptions = new RequestOptions();
    return apiHelper.fetchGetJson(
      `${getApplicationServer()}/api/v1/users/${userId}`,
      requestOptions,
    );
  },

  async deactivateUser(userId: string): Promise<{ message: string }> {
    const requestOptions: RequestOptions = new RequestOptions();
    return apiHelper.fetchPostJson(
      `${getApplicationServer()}/api/v1/users/${userId}/deactivate`,
      requestOptions,
    );
  },

  // Ends the user's MFA code lockout and the email-wide sign-in slowdown.
  async clearLockouts(userId: string): Promise<{ message: string }> {
    return apiHelper.fetchPostJson(
      `${getApplicationServer()}/api/v1/users/${userId}/clear-lockouts`,
      new RequestOptions(),
    );
  },

  async deleteUser(userId: string): Promise<{ message: string }> {
    const requestOptions: RequestOptions = new RequestOptions();
    return apiHelper.fetchDeleteJson(
      `${getApplicationServer()}/api/v1/users/${userId}`,
      requestOptions,
    );
  },

  async activateUser(userId: string): Promise<{ message: string }> {
    const requestOptions: RequestOptions = new RequestOptions();
    return apiHelper.fetchPostJson(
      `${getApplicationServer()}/api/v1/users/${userId}/activate`,
      requestOptions,
    );
  },

  async changeUserRole(
    userId: string,
    roleRequest: ChangeUserRoleRequest,
  ): Promise<{ message: string }> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify(roleRequest));
    return apiHelper.fetchPutJson(
      `${getApplicationServer()}/api/v1/users/${userId}/role`,
      requestOptions,
    );
  },

  // Lets an admin unblock an invited user when no SMTP is configured.
  async setUserPassword(
    userId: string,
    password: string,
    mfaCode?: string,
  ): Promise<{ message: string }> {
    const requestOptions: RequestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify({ password, mfaCode }));
    return apiHelper.fetchPostJson(
      `${getApplicationServer()}/api/v1/users/${userId}/set-password`,
      requestOptions,
    );
  },
};
