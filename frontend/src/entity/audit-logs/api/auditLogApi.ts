import { getApiBase, getApplicationServer } from '../../../constants';
import RequestOptions from '../../../shared/api/RequestOptions';
import { apiHelper } from '../../../shared/api/apiHelper';
import type { GetAuditLogsRequest } from '../model/GetAuditLogsRequest';
import type { GetAuditLogsResponse } from '../model/GetAuditLogsResponse';

export const auditLogApi = {
  async getGlobalAuditLogs(request?: GetAuditLogsRequest): Promise<GetAuditLogsResponse> {
    const requestOptions: RequestOptions = new RequestOptions();

    // MCP calls are recorded where MCP is served: this server (the control
    // plane), not the selected Site.
    const base = request?.category === 'mcp' ? `${getApplicationServer()}/api/v1` : getApiBase();
    let url = `${base}/audit-logs/global`;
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
    if (request?.cursor) {
      params.append('cursor', request.cursor);
    }
    for (const key of ['user', 'action', 'sortBy', 'sortOrder', 'category', 'tokenId'] as const) {
      const value = request?.[key]?.trim();
      if (value) params.append(key, value);
    }

    if (params.toString()) {
      url += `?${params.toString()}`;
    }

    return apiHelper.fetchGetJson(url, requestOptions);
  },

  async getUserAuditLogs(
    userId: string,
    request?: GetAuditLogsRequest,
  ): Promise<GetAuditLogsResponse> {
    const requestOptions: RequestOptions = new RequestOptions();

    let url = `${getApiBase()}/audit-logs/users/${userId}`;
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
    if (request?.cursor) {
      params.append('cursor', request.cursor);
    }

    if (params.toString()) {
      url += `?${params.toString()}`;
    }

    return apiHelper.fetchGetJson(url, requestOptions);
  },
};
