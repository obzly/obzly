import type { LogSampleRule } from '../../../entity/projects';

// How message patterns print a request's path.
const REQUEST = /<path>|<health>|HTTP\//;

/**
 * Whether a rule may drop access logs, which are info lines (or have no
 * level): one that keeps every line doesn't, nor one for another level or for
 * a pattern that isn't a request.
 */
const mayDropAccessLogs = (rule: LogSampleRule): boolean =>
  rule.rate < 1 &&
  ['', 'info', 'unknown'].includes(rule.level.toLowerCase()) &&
  (!rule.pattern || !rule.patternText || REQUEST.test(rule.patternText));

export const areAccessLogsSampled = (rules: LogSampleRule[]): boolean =>
  rules.some(mayDropAccessLogs);
