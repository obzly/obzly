import type { LogSampleRule, LogSampleStats } from '../../../entity/projects';
import type { NoisyPattern } from '../../../entity/query';
import { WORKLOAD_PREFIX, quoteSearchValue } from './logInsights';

// Log sampling rules as Volume & noise and Patterns show and change them.

/** The source (a rule's service) of logs with neither a service nor a pod name. */
export const NO_SERVICE = '(no service)';

/** A rule's service in words. */
export const sourceLabel = (source: string): string => {
  if (source === '') return 'any service';
  if (source === NO_SERVICE) return 'no service';
  return source.startsWith(WORKLOAD_PREFIX)
    ? `${source.slice(WORKLOAD_PREFIX.length)} (workload)`
    : source;
};

/** The lines a rule may apply to. */
export interface SampledLines {
  /** What a rule names as their service; '' on a Site before v1.3.11 for none. */
  source: string;
  level: string;
  /** The pattern's hash, then those of earlier versions. */
  hashes: string[];
}

export const linesOf = (
  n: Pick<NoisyPattern, 'service' | 'source' | 'level' | 'hash' | 'hashes'>,
): SampledLines => ({
  source: n.source ?? n.service,
  level: n.level,
  hashes: n.hashes ?? [n.hash],
});

const sameText = (a: string, b: string) => a.toLowerCase() === b.toLowerCase();

/** The rule that decides about lines: the first that matches, as at ingest. */
export const ruleInEffect = (rules: LogSampleRule[], lines: SampledLines): LogSampleRule | null =>
  rules.find(
    (rule) =>
      (!rule.service || rule.service === lines.source) &&
      (!rule.level || sameText(rule.level, lines.level)) &&
      (!rule.pattern || lines.hashes.includes(rule.pattern)),
  ) ?? null;

/** Whether two rules are for the same logs, whatever share they keep. */
export const isSameRule = (
  a: Pick<LogSampleRule, 'service' | 'level' | 'pattern'>,
  b: Pick<LogSampleRule, 'service' | 'level' | 'pattern'>,
): boolean =>
  a.service === b.service && sameText(a.level, b.level) && (a.pattern ?? '') === (b.pattern ?? '');

export const statsOf = (
  stats: LogSampleStats[] | null | undefined,
  rule: LogSampleRule,
): LogSampleStats | undefined => stats?.find((s) => isSameRule(s, rule));

/**
 * Lines per day before the rule in effect removed some. Its own count tells
 * for a rule of just these lines; of a broader one only its share is known.
 */
export const sentPerDay = (
  storedPerDay: number,
  rule: LogSampleRule | null,
  stats?: LogSampleStats,
): number => {
  if (!rule) return storedPerDay;
  if (rule.pattern && rule.service && rule.level && stats) return storedPerDay + stats.removed;
  return rule.rate > 0 ? storedPerDay / rule.rate : storedPerDay;
};

/** How a noisy pattern's last 24 hours compare with its usual day; null for about the same. */
export const dayTrend = (
  n: Pick<NoisyPattern, 'perDay' | 'usualPerDay'>,
): { text: string; isMore: boolean } | null => {
  if (n.perDay === 0) return { text: 'stopped', isMore: false };
  if (n.usualPerDay === undefined) return null;
  if (n.usualPerDay === 0) return { text: 'new', isMore: true };
  const ratio = n.perDay / n.usualPerDay;
  return ratio >= 2 ? { text: `×${ratio.toFixed(ratio < 10 ? 1 : 0)}`, isMore: true } : null;
};

const LISTED = 10;

/** The 10 patterns with most lines (or most stored bytes) a day, then those that stopped. */
export const rankNoisy = (
  noisy: NoisyPattern[],
  measure: 'lines' | 'bytes',
  bytesPerLine: number,
): NoisyPattern[] => {
  const size = (n: NoisyPattern) =>
    n.perDay * (measure === 'bytes' ? (n.bytesPerLine ?? bytesPerLine) : 1);
  return [
    ...noisy
      .filter((n) => n.perDay > 0)
      .sort((a, b) => size(b) - size(a))
      .slice(0, LISTED),
    ...noisy.filter((n) => n.perDay === 0),
  ];
};

/** Search clauses for the logs of a source. */
export const sourceClauses = (source: string): string[] => {
  if (source === NO_SERVICE || source === '') return ['-service_name:*'];
  return source.startsWith(WORKLOAD_PREFIX)
    ? ['-service_name:*', `k8s_pod_name:${quoteSearchValue(source.slice(WORKLOAD_PREFIX.length))}`]
    : [`service_name=${quoteSearchValue(source)}`];
};

/** Search clauses for a noisy pattern's logs. */
export const noisyClauses = (
  n: Pick<NoisyPattern, 'hash' | 'service' | 'source' | 'level'>,
): string[] => [
  `pattern_hash:${n.hash}`,
  ...sourceClauses(n.source ?? n.service),
  ...(n.level ? [`level=${quoteSearchValue(n.level)}`] : []),
];

/** The rules with this one's share changed, in its place. */
export const withRuleRate = (
  rules: LogSampleRule[],
  rule: LogSampleRule,
  rate: number,
): LogSampleRule[] => {
  if (!rules.some((r) => isSameRule(r, rule))) {
    throw new Error('This rule was removed in the meantime. Refresh the page.');
  }
  return rules.map((r) => (isSameRule(r, rule) ? { ...r, rate } : r));
};

export const withoutRule = (rules: LogSampleRule[], rule: LogSampleRule): LogSampleRule[] =>
  rules.filter((r) => !isSameRule(r, rule));
