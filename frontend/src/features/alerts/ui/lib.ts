import type { AlertRule, AlertView, Matcher, RuleRequest } from '../../../entity/alerting';
import type { PillTone } from './bits';

export const BUDGET_TIP = 'Kept by an AI budget; change it in AI Observability, Budgets.';
export const SYNTHETICS_TIP =
  "Kept by a Synthetics monitor's alerts in the control plane; change it there.";
export const COST_TIP =
  'Kept by Cost (a budget, anomalies or commitments ending); change it there.';
export const HEALTH_TIP = "Obzly's own health alert; choose its channels in Settings, Health.";
export const POSTURE_TIP = "Kept by Posture's alerts; change it in Posture.";

export interface ManagedRuleInfo {
  label: string;
  tone: PillTone;
  tip: string;
}

// A log pattern's hash names it; whether it is new or spiking changes with time.
const PATTERN_DETAIL_LABELS = ['change', 'pattern'];

/** Silences exactly this series: its labels must match, for a log pattern its hash. */
export const silenceMatchers = (alert: Pick<AlertView, 'ruleName' | 'labels'>): Matcher[] =>
  Object.entries({ alertname: alert.ruleName, ...alert.labels })
    .filter(([name]) => !('pattern_hash' in alert.labels && PATTERN_DETAIL_LABELS.includes(name)))
    .map(([name, value]) => ({ name, value }));

/** The rule can't be judged yet, which needs nothing done about it. */
export const isWaitingForHistory = (lastError: string): boolean =>
  lastError.startsWith('waiting for more log history');

/** Nor does this: a new or changed rule waits up to two minutes for the newest rows. */
export const isRuleWaiting = (rule: Pick<AlertRule, 'lastError' | 'lastEvalAt'>): boolean =>
  isWaitingForHistory(rule.lastError) ||
  (!rule.lastEvalAt && rule.lastError.startsWith('not evaluated: rows that arrived after'));

/** Which feature keeps a managed rule (by its managedBy prefix), or undefined. */
export const managedRuleInfo = (
  rule: Pick<AlertRule, 'managedBy'>,
): ManagedRuleInfo | undefined => {
  const managedBy = rule.managedBy;
  if (!managedBy) return undefined;
  if (managedBy.startsWith('ai-budget:'))
    return { label: 'Budget', tone: 'purple', tip: BUDGET_TIP };
  if (managedBy.startsWith('cloud-cost:')) return { label: 'Cost', tone: 'muted', tip: COST_TIP };
  if (managedBy.startsWith('cloud-posture:'))
    return { label: 'Posture', tone: 'muted', tip: POSTURE_TIP };
  if (managedBy === 'site-health') return { label: 'Health', tone: 'muted', tip: HEALTH_TIP };
  return { label: 'Synthetics', tone: 'info', tip: SYNTHETICS_TIP };
};

export const errorMessage = (error: unknown, fallback: string) =>
  error instanceof Error ? error.message : fallback;

export const toRequest = (rule: AlertRule): RuleRequest => ({
  name: rule.name,
  enabled: rule.enabled,
  source: rule.source,
  query: rule.query,
  comparison: rule.comparison,
  threshold: rule.threshold,
  windowSeconds: rule.windowSeconds,
  intervalSeconds: rule.intervalSeconds,
  forSeconds: rule.forSeconds,
  repeatSeconds: rule.repeatSeconds,
  labels: rule.labels,
  summary: rule.summary,
  channelIds: rule.channelIds,
  severity: rule.severity,
  description: rule.description,
  groupAlerts: rule.groupAlerts,
});

/** A logs_sql rule's SQL on one short line, for the rules list. */
export const ruleSqlSummary = (sql: string, maxChars = 60): string => {
  const line = sql.replace(/\s+/g, ' ').trim();
  return line.length > maxChars ? `${line.slice(0, maxChars - 1)}…` : line;
};
