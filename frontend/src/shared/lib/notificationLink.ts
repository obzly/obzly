// A link that opens a view in Obzly: /?site=…&project=…&tab=…, from a
// notification's "Open in Obzly" (alerting/templates.go) or an MCP result's
// uiUrl (mcp/links.go):
//   tab=alerts&rule=…, tab=incidents&session=…, tab=search&q=…&from=…&to=…,
//   tab=traces&trace=…&at=…, tab=dashboards&dashboard=…,
//   tab=rum&view=…&app=….

export type LinkTab = 'alerts' | 'incidents' | 'search' | 'traces' | 'dashboards' | 'rum';

export interface NotificationLink {
  siteId?: string;
  projectId: string;
  tab: LinkTab;
  ruleId?: string;
  sessionId?: string;
  /** search: the search-bar text and window (ISO times). */
  query?: string;
  from?: string;
  to?: string;
  /** traces: the trace and a time near it. */
  traceId?: string;
  at?: string;
  dashboardId?: string;
  /** rum: the section and web app. */
  view?: string;
  appId?: string;
}

const ID = /^[A-Za-z0-9._-]{1,128}$/;
const TABS: readonly LinkTab[] = ['alerts', 'incidents', 'search', 'traces', 'dashboards', 'rum'];
const MAX_QUERY_LENGTH = 4000;
const LINK_PARAMS = [
  'site',
  'project',
  'tab',
  'rule',
  'session',
  'q',
  'from',
  'to',
  'trace',
  'at',
  'dashboard',
  'view',
  'app',
];

const isLinkTab = (tab: string | null): tab is LinkTab => TABS.includes(tab as LinkTab);

/** The link in search, or undefined when it isn't one. */
export const parseNotificationLink = (search: string): NotificationLink | undefined => {
  const params = new URLSearchParams(search);
  const projectId = params.get('project') ?? '';
  const tab = params.get('tab');
  if (!ID.test(projectId) || !isLinkTab(tab)) return undefined;
  const optional = (name: string) => {
    const value = params.get(name);
    return value && ID.test(value) ? value : undefined;
  };
  const time = (name: string) => {
    const value = params.get(name);
    return value && !Number.isNaN(Date.parse(value)) ? value : undefined;
  };
  const query = params.get('q') ?? undefined;
  return {
    projectId,
    tab,
    siteId: optional('site'),
    ruleId: tab === 'alerts' ? optional('rule') : undefined,
    sessionId: tab === 'incidents' ? optional('session') : undefined,
    query: tab === 'search' && query && query.length <= MAX_QUERY_LENGTH ? query : undefined,
    from: tab === 'search' ? time('from') : undefined,
    to: tab === 'search' ? time('to') : undefined,
    traceId: tab === 'traces' ? optional('trace') : undefined,
    at: tab === 'traces' ? time('at') : undefined,
    dashboardId: tab === 'dashboards' ? optional('dashboard') : undefined,
    view: tab === 'rum' ? optional('view') : undefined,
    appId: tab === 'rum' ? optional('app') : undefined,
  };
};

/** search without the link's parameters, so a reload doesn't open it again. */
export const withoutNotificationLink = (search: string): string => {
  const params = new URLSearchParams(search);
  for (const name of LINK_PARAMS) params.delete(name);
  const rest = params.toString();
  return rest ? `?${rest}` : '';
};
