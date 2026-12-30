import type { Panel, Tab, Variable } from '../../../entity/dashboards';
import type { ConditionNode, QueryNode } from '../../../entity/query';

// Built on the fields the AWS WAF data source copies (awsWafDataSource.ts) and on the WAF
// record itself, which is the log's message. Most panels are log queries that work over any
// range; the Rule details tab reads the message with SQL, which loads the whole range first,
// so it is meant for short ranges.

type GridPos = Panel['gridPos'];
type LogsOptions = Pick<
  Panel,
  'groupField' | 'limit' | 'topGroups' | 'measure' | 'measureField' | 'unit' | 'higherIs'
>;

const grid = (x: number, y: number, w: number, h: number): GridPos => ({ x, y, w, h });

const field = (name: string) => `json_extract_string(fields, '$.${name}')`;
const BLOCK_SHARE = `avg(CASE WHEN ${field('action')} = 'BLOCK' THEN 1.0 ELSE 0.0 END)`;

/** The service whose WAF logs a dashboard shows; null for every log with a WAF record. */
export type WafService = string | null;

export const DEFAULT_WAF_SERVICE = 'aws-waf';

const WEB_ACL_VARIABLE = 'webacl';

/** Every log that carries a WAF record, whatever its service. */
export const HAS_WAF_RECORD: ConditionNode = {
  field: 'webaclId',
  operator: 'exists',
  value: null,
};

export interface WafTemplateOptions {
  service?: WafService;
  /** Off for a Site older than v1.3.11, which can't store the variable. */
  webAclVariable?: boolean;
}

// Stands for the WAF filter until the SQL's layout is collapsed, so spaces in a service name stay.
const WAF_SLOT = '\uE000';

const sqlString = (text: string) => `'${text.replace(/'/g, "''")}'`;

/** What the panels are built from, for one service or for all WAF logs. */
function wafPanels({ service = DEFAULT_WAF_SERVICE, webAclVariable = true }: WafTemplateOptions) {
  const isWaf: ConditionNode =
    service === null
      ? HAS_WAF_RECORD
      : { field: 'service_name', operator: 'equals', value: service };
  const whereWaf =
    service === null
      ? `${field('webaclId')} IS NOT NULL`
      : `${field('service_name')} = ${sqlString(service)}`;
  // Left out while no web ACL is selected (dashboardVariables.ts).
  const webAcl: ConditionNode[] = webAclVariable
    ? [{ field: 'webaclId', operator: 'equals', value: `\${${WEB_ACL_VARIABLE}}` }]
    : [];

  const wafAnd = (...conditions: ConditionNode[]): QueryNode => {
    const children = [isWaf, ...conditions, ...webAcl].map((condition) => ({
      type: 'condition' as const,
      condition,
    }));
    return children.length === 1
      ? children[0]
      : { type: 'logical', logic: { operator: 'and', children } };
  };
  const IS_WAF = wafAnd();

  const logs = (
    title: string,
    type: Panel['type'],
    gridPos: GridPos,
    query: QueryNode = IS_WAF,
    options: LogsOptions = {},
  ): Panel => ({
    id: crypto.randomUUID(),
    title,
    type,
    source: 'logs',
    query,
    gridPos,
    ...options,
  });

  const sql = (
    title: string,
    type: Panel['type'],
    gridPos: GridPos,
    text: string,
    unit?: Panel['unit'],
  ): Panel => ({
    id: crypto.randomUUID(),
    title,
    type,
    source: 'logs_sql',
    sql: text.replace(/\s+/g, ' ').trim().split(WAF_SLOT).join(whereWaf),
    // Loads only these logs into the SQL's table, not the whole project. The web ACL is
    // chosen here too: a variable never becomes part of the SQL.
    query: IS_WAF,
    gridPos,
    ...(unit && { unit }),
  });

  return {
    wafAnd,
    logs,
    sql,
    IS_WAF,
    BLOCKED: wafAnd({ field: 'action', operator: 'equals', value: 'BLOCK' }),
  };
}

type WafPanels = ReturnType<typeof wafPanels>;

const WHERE_WAF = WAF_SLOT;
const WHERE_BLOCKED = `${WHERE_WAF} AND ${field('action')} = 'BLOCK'`;

/** The 20 commonest values of a list in the WAF record (labels, match details...). */
const topOfList = (path: string, where: string, column: string) =>
  `SELECT ${column}, count(*) AS requests
   FROM (SELECT unnest(json_extract_string(message, '${path}')) AS ${column} FROM logs WHERE ${where})
   GROUP BY ${column} ORDER BY requests DESC LIMIT 20`;

const RULE_GROUP_TERMINATING = `'[{"ruleGroupId":"VARCHAR","terminatingRule":{"ruleId":"VARCHAR","action":"VARCHAR"}}]'`;
const RULE_GROUP_COUNTED = `'[{"ruleGroupId":"VARCHAR","nonTerminatingMatchingRules":[{"ruleId":"VARCHAR","action":"VARCHAR"}]}]'`;
const MATCHED_RULES = `'[{"ruleId":"VARCHAR","action":"VARCHAR"}]'`;
const HEADERS = `'[{"name":"VARCHAR","value":"VARCHAR"}]'`;

function overviewTab({ logs, wafAnd, IS_WAF, BLOCKED }: WafPanels): Tab {
  return {
    id: crypto.randomUUID(),
    title: 'Overview',
    panels: [
      logs('Requests', 'stat', grid(0, 0, 2, 4)),
      logs('Blocked', 'statTrend', grid(2, 0, 2, 4), BLOCKED, { higherIs: 'bad' }),
      logs(
        'Allowed',
        'stat',
        grid(4, 0, 2, 4),
        wafAnd({ field: 'action', operator: 'equals', value: 'ALLOW' }),
      ),
      logs(
        'CAPTCHA or challenge',
        'stat',
        grid(6, 0, 2, 4),
        wafAnd({ field: 'action', operator: 'in', value: ['CAPTCHA', 'CHALLENGE'] }),
      ),
      logs('Client IPs', 'stat', grid(8, 0, 2, 4), IS_WAF, {
        measure: 'distinct',
        measureField: 'httpRequest_clientIp',
      }),
      logs('Countries', 'stat', grid(10, 0, 2, 4), IS_WAF, {
        measure: 'distinct',
        measureField: 'httpRequest_country',
      }),
      logs('Requests by action', 'stackedBar', grid(0, 4, 8, 9), IS_WAF, {
        groupField: 'action',
        topGroups: 5,
      }),
      logs('Action split', 'donut', grid(8, 4, 4, 9), IS_WAF, { groupField: 'action', limit: 5 }),
      logs('Blocked requests by rule', 'line', grid(0, 13, 8, 9), BLOCKED, {
        groupField: 'terminatingRuleId',
        topGroups: 8,
      }),
      logs('Blocks by rule type', 'donut', grid(8, 13, 4, 9), BLOCKED, {
        groupField: 'terminatingRuleType',
        limit: 5,
      }),
      logs('Rules that blocked', 'rankedList', grid(0, 22, 4, 9), BLOCKED, {
        groupField: 'terminatingRuleId',
        limit: 15,
      }),
      logs('Requests by web ACL', 'rankedList', grid(4, 22, 4, 9), IS_WAF, {
        groupField: 'webaclId',
        limit: 10,
      }),
      logs('Requests by source type', 'donut', grid(8, 22, 4, 9), IS_WAF, {
        groupField: 'httpSourceName',
        limit: 6,
      }),
      logs('Requests by protected resource', 'rankedList', grid(0, 31, 6, 8), IS_WAF, {
        groupField: 'httpSourceId',
        limit: 10,
      }),
      logs('Blocks by protected resource', 'rankedList', grid(6, 31, 6, 8), BLOCKED, {
        groupField: 'httpSourceId',
        limit: 10,
      }),
    ],
  };
}

function clientsTab({ logs, wafAnd, IS_WAF, BLOCKED }: WafPanels): Tab {
  return {
    id: crypto.randomUUID(),
    title: 'Clients and targets',
    panels: [
      logs('Top blocked client IPs', 'rankedList', grid(0, 0, 4, 9), BLOCKED, {
        groupField: 'httpRequest_clientIp',
        limit: 15,
      }),
      logs('Top client IPs', 'rankedList', grid(4, 0, 4, 9), IS_WAF, {
        groupField: 'httpRequest_clientIp',
        limit: 15,
      }),
      logs('Blocked by country', 'rankedList', grid(8, 0, 4, 9), BLOCKED, {
        groupField: 'httpRequest_country',
        limit: 15,
      }),
      logs('Requests by country', 'line', grid(0, 9, 8, 9), IS_WAF, {
        groupField: 'httpRequest_country',
        topGroups: 6,
      }),
      logs('Country split', 'donut', grid(8, 9, 4, 9), IS_WAF, {
        groupField: 'httpRequest_country',
        limit: 10,
      }),
      logs('Top blocked URIs', 'rankedList', grid(0, 18, 6, 9), BLOCKED, {
        groupField: 'httpRequest_uri',
        limit: 15,
      }),
      logs('Top URIs', 'rankedList', grid(6, 18, 6, 9), IS_WAF, {
        groupField: 'httpRequest_uri',
        limit: 15,
      }),
      logs('Requests by host', 'rankedList', grid(0, 27, 4, 9), IS_WAF, {
        groupField: 'httpRequest_host',
        limit: 10,
      }),
      logs('Blocked by host', 'rankedList', grid(4, 27, 4, 9), BLOCKED, {
        groupField: 'httpRequest_host',
        limit: 10,
      }),
      logs('HTTP methods', 'donut', grid(8, 27, 4, 9), IS_WAF, {
        groupField: 'httpRequest_httpMethod',
        limit: 8,
      }),
      logs('Blocked JA4 fingerprints', 'rankedList', grid(0, 36, 4, 9), BLOCKED, {
        groupField: 'ja4Fingerprint',
        limit: 10,
      }),
      logs('Blocked JA3 fingerprints', 'rankedList', grid(4, 36, 4, 9), BLOCKED, {
        groupField: 'ja3Fingerprint',
        limit: 10,
      }),
      logs('HTTP versions', 'donut', grid(8, 36, 4, 9), IS_WAF, {
        groupField: 'httpRequest_httpVersion',
        limit: 6,
      }),
      logs('Request body size, p95', 'line', grid(0, 45, 6, 8), IS_WAF, {
        measure: 'p95',
        measureField: 'requestBodySize',
        unit: 'bytes',
      }),
      logs('Largest request body', 'stat', grid(6, 45, 3, 4), IS_WAF, {
        measure: 'max',
        measureField: 'requestBodySize',
        unit: 'bytes',
      }),
      logs(
        'Bodies too large to inspect',
        'stat',
        grid(9, 45, 3, 4),
        wafAnd({ field: 'oversizeFields', operator: 'exists', value: null }),
      ),
      logs('Schemes', 'donut', grid(6, 49, 6, 4), IS_WAF, {
        groupField: 'httpRequest_scheme',
        limit: 4,
      }),
    ],
  };
}

function ruleDetailsTab({ sql }: WafPanels): Tab {
  return {
    id: crypto.randomUUID(),
    title: 'Rule details (SQL, short ranges)',
    panels: [
      sql(
        'Block rate',
        'line',
        grid(0, 0, 8, 8),
        `SELECT time_bucket(INTERVAL '5 minutes', timestamp) AS time, ${BLOCK_SHARE} AS block_rate
         FROM logs WHERE ${WHERE_WAF} GROUP BY 1 ORDER BY 1`,
        'percent',
      ),
      sql(
        'Block rate, whole range',
        'stat',
        grid(8, 0, 4, 8),
        `SELECT ${BLOCK_SHARE} AS block_rate FROM logs WHERE ${WHERE_WAF}`,
        'percent',
      ),
      sql(
        'Managed rules that blocked',
        'table',
        grid(0, 8, 6, 9),
        `SELECT rg.ruleGroupId AS rule_group, rg.terminatingRule.ruleId AS rule,
           rg.terminatingRule.action AS action, count(*) AS requests
         FROM (SELECT unnest(from_json(json_extract(message, '$.ruleGroupList'), ${RULE_GROUP_TERMINATING})) AS rg
           FROM logs WHERE ${WHERE_WAF})
         WHERE rg.terminatingRule.ruleId IS NOT NULL GROUP BY ALL ORDER BY requests DESC LIMIT 50`,
      ),
      sql(
        'Count-mode matches (would have acted)',
        'table',
        grid(6, 8, 6, 9),
        `SELECT coalesce(m.rule_group, '(web ACL rule)') AS rule_group, m.rule, m.action, count(*) AS requests
         FROM (SELECT unnest(list_concat(
           list_transform(from_json(json_extract(message, '$.nonTerminatingMatchingRules'), ${MATCHED_RULES}),
             r -> {'rule_group': NULL::VARCHAR, 'rule': r.ruleId, 'action': r.action}),
           flatten(list_transform(from_json(json_extract(message, '$.ruleGroupList'), ${RULE_GROUP_COUNTED}),
             g -> list_transform(coalesce(g.nonTerminatingMatchingRules, []),
               r -> {'rule_group': g.ruleGroupId, 'rule': r.ruleId, 'action': r.action}))))) AS m
           FROM logs WHERE ${WHERE_WAF})
         GROUP BY ALL ORDER BY requests DESC LIMIT 50`,
      ),
      sql(
        'Labels on blocked requests',
        'rankedList',
        grid(0, 17, 6, 9),
        topOfList('$.labels[*].name', WHERE_BLOCKED, 'label'),
      ),
      sql(
        'Labels on all requests',
        'rankedList',
        grid(6, 17, 6, 9),
        topOfList('$.labels[*].name', WHERE_WAF, 'label'),
      ),
      sql(
        'Attack types that blocked',
        'donut',
        grid(0, 26, 4, 9),
        topOfList('$.terminatingRuleMatchDetails[*].conditionType', WHERE_BLOCKED, 'attack'),
      ),
      sql(
        'Where the match was found',
        'donut',
        grid(4, 26, 4, 9),
        topOfList('$.terminatingRuleMatchDetails[*].location', WHERE_BLOCKED, 'location'),
      ),
      sql(
        'Rate-based rules',
        'rankedList',
        grid(8, 26, 4, 9),
        topOfList('$.rateBasedRuleList[*].rateBasedRuleName', WHERE_WAF, 'rule'),
      ),
      sql(
        'User agents of blocked requests',
        'rankedList',
        grid(0, 35, 12, 9),
        `SELECT coalesce(list_filter(from_json(json_extract(message, '$.httpRequest.headers'), ${HEADERS}),
           h -> lower(h.name) = 'user-agent')[1].value, '(none)') AS user_agent, count(*) AS requests
         FROM logs WHERE ${WHERE_BLOCKED} GROUP BY 1 ORDER BY requests DESC LIMIT 20`,
      ),
      sql(
        'Latest blocked or challenged requests',
        'table',
        grid(0, 44, 12, 12),
        `SELECT timestamp AS time, ${field('action')} AS action,
           ${field('httpRequest_clientIp')} AS client_ip, ${field('httpRequest_country')} AS country,
           ${field('httpRequest_httpMethod')} AS method, ${field('httpRequest_host')} AS host,
           ${field('httpRequest_uri')} AS uri, ${field('terminatingRuleId')} AS rule,
           list_filter(from_json(json_extract(message, '$.ruleGroupList'), ${RULE_GROUP_TERMINATING}),
             g -> g.terminatingRule.ruleId IS NOT NULL)[1].terminatingRule.ruleId AS managed_rule,
           ${field('ja4Fingerprint')} AS ja4
         FROM logs WHERE ${WHERE_WAF} AND ${field('action')} <> 'ALLOW'
         ORDER BY timestamp DESC LIMIT 200`,
      ),
    ],
  };
}

export function awsWafTabs(options: WafTemplateOptions = {}): Tab[] {
  const panels = wafPanels(options);
  return [overviewTab(panels), clientsTab(panels), ruleDetailsTab(panels)];
}

export function awsWafVariables(service: WafService = DEFAULT_WAF_SERVICE): Variable[] {
  return [
    {
      key: WEB_ACL_VARIABLE,
      label: 'Web ACL',
      source: 'logField',
      logFieldName: 'webaclId',
      ...(service !== null && { logServiceName: service }),
    },
  ];
}
