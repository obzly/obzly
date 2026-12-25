import { getApiBase } from '../../../constants';
import RequestOptions from '../../../shared/api/RequestOptions';
import { apiHelper } from '../../../shared/api/apiHelper';
import type {
  RumApp,
  RumAppRequest,
  RumAppsResponse,
  RumErrorDetail,
  RumErrorsResponse,
  RumOverview,
  RumPageDetail,
  RumPagesResponse,
  RumQuery,
  RumSessionDetail,
  RumSessionsResponse,
} from '../model/Rum';

// Site data: through the control plane's /sites/{id} proxy in multi-site mode.
const base = (projectId: string) => `${getApiBase()}/projects/${projectId}/rum`;

/** The query string every read shares. */
export const rumQueryString = (query: RumQuery, extra: Record<string, string> = {}): string => {
  const params = new URLSearchParams({ app: query.app, range: query.range });
  if (query.filter) {
    params.set('filterType', query.filter.type);
    params.set('filterValue', query.filter.value);
  }
  for (const [name, value] of Object.entries(extra)) params.set(name, value);
  return params.toString();
};

const get = <T>(url: string, signal?: AbortSignal): Promise<T> =>
  apiHelper.fetchGetJson(url, new RequestOptions().setSignal(signal));

export const rumApi = {
  apps: (projectId: string, signal?: AbortSignal): Promise<RumAppsResponse> =>
    get(`${base(projectId)}/apps`, signal),

  createApp: (projectId: string, request: RumAppRequest): Promise<RumApp> =>
    apiHelper.fetchPostJson(
      `${base(projectId)}/apps`,
      new RequestOptions().setBody(JSON.stringify(request)),
    ),

  updateApp: (projectId: string, appId: string, request: RumAppRequest): Promise<RumApp> =>
    apiHelper.fetchPutJson(
      `${base(projectId)}/apps/${appId}`,
      new RequestOptions().setBody(JSON.stringify(request)),
    ),

  // Raw: the answer may have no body.
  deleteApp: (projectId: string, appId: string): Promise<string> =>
    apiHelper.fetchDeleteRaw(`${base(projectId)}/apps/${appId}`, new RequestOptions()),

  overview: (projectId: string, query: RumQuery, signal?: AbortSignal): Promise<RumOverview> =>
    get(`${base(projectId)}/overview?${rumQueryString(query)}`, signal),

  pages: (projectId: string, query: RumQuery, signal?: AbortSignal): Promise<RumPagesResponse> =>
    get(`${base(projectId)}/pages?${rumQueryString(query)}`, signal),

  page: (
    projectId: string,
    query: RumQuery,
    page: string,
    signal?: AbortSignal,
  ): Promise<RumPageDetail> =>
    get(`${base(projectId)}/page?${rumQueryString(query, { page })}`, signal),

  errors: (projectId: string, query: RumQuery, signal?: AbortSignal): Promise<RumErrorsResponse> =>
    get(`${base(projectId)}/errors?${rumQueryString(query)}`, signal),

  error: (
    projectId: string,
    query: RumQuery,
    group: string,
    signal?: AbortSignal,
  ): Promise<RumErrorDetail> =>
    get(`${base(projectId)}/errors/${encodeURIComponent(group)}?${rumQueryString(query)}`, signal),

  sessions: (
    projectId: string,
    query: RumQuery,
    page: { cursor?: string; limit: number },
    signal?: AbortSignal,
  ): Promise<RumSessionsResponse> =>
    get(
      `${base(projectId)}/sessions?${rumQueryString(query, {
        limit: String(page.limit),
        ...(page.cursor ? { cursor: page.cursor } : {}),
      })}`,
      signal,
    ),

  session: (
    projectId: string,
    query: RumQuery,
    sessionId: string,
    signal?: AbortSignal,
  ): Promise<RumSessionDetail> =>
    get(
      `${base(projectId)}/sessions/${encodeURIComponent(sessionId)}?${rumQueryString(query)}`,
      signal,
    ),
};
