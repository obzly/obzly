import type { PatternTrend } from '../../../entity/query';
import { ERROR_LEVELS, WARN_LEVELS } from './logInsights';

/** Patterns that differ in one word only, such as a name in free text. */
export interface PatternGroup {
  key: string;
  /** The shared text, with "…" where the patterns differ. */
  template: string;
  patterns: PatternTrend[];
  count: number;
  series: number[];
}

/** From this many patterns an hour, the messages are likely to hold free text. */
export const MANY_PATTERNS_PER_HOUR = 1000;

const MIN_WORDS = 4;
const MAX_WORDS = 60;
// Fewer different words at one place may each be an event of their own.
const MIN_VALUES = 10;

// Words that tell what happened, so patterns that differ in them stay apart.
const EVENT_WORDS = new Set([
  ...ERROR_LEVELS,
  ...WARN_LEVELS,
  ...['info', 'debug', 'trace', 'notice', 'panic', 'alert', 'emergency'],
  ...[
    'ok',
    'success',
    'successful',
    'successfully',
    'failure',
    'fail',
    'fails',
    'invalid',
    'valid',
  ],
  ...['error', 'errors', 'exception', 'timeout', 'abort', 'crash', 'denied', 'down', 'up', 'lost'],
  ...['on', 'off', 'yes', 'no', 'not', 'true', 'false', 'null', 'none', 'open', 'close', 'shut'],
  ...['start', 'stop', 'end', 'begin', 'create', 'update', 'delete', 'read', 'write', 'done'],
  ...['get', 'head', 'post', 'put', 'patch', 'options', 'connect'],
]);

/**
 * The patterns with those that differ only in one word as a group, placed
 * where its first pattern was. Only patterns of one level, one set of services
 * and one kind of change are grouped, and only when many differ in that word.
 */
export const groupSimilarPatterns = (patterns: PatternTrend[]): (PatternTrend | PatternGroup)[] => {
  const candidates = new Map<string, { pattern: PatternTrend; word: string }[]>();
  for (const pattern of patterns) {
    const words = pattern.pattern.trim().split(/\s+/);
    if (words.length < MIN_WORDS || words.length > MAX_WORDS) continue;
    words.forEach((word, i) => {
      if (!isName(word)) return;
      const rest = [...words.slice(0, i), '…', ...words.slice(i + 1)];
      // Enough of its own text, not only placeholders.
      if (rest.filter((w) => /\p{L}{2}/u.test(w.replace(/<\w+>/g, ' '))).length < MIN_WORDS - 1) {
        return;
      }
      const key = [
        pattern.level,
        [...pattern.services].sort().join(','),
        pattern.change,
        rest.join(' '),
      ].join('\n');
      const similar = candidates.get(key);
      if (similar) similar.push({ pattern, word });
      else candidates.set(key, [{ pattern, word }]);
    });
  }

  const groupOf = new Map<PatternTrend, PatternGroup>();
  for (const [key, all] of [...candidates].sort((a, b) => b[1].length - a[1].length)) {
    const members = all.filter(({ pattern }) => !groupOf.has(pattern));
    if (new Set(members.map(({ word }) => word)).size < MIN_VALUES) continue;
    const inGroup = members.map(({ pattern }) => pattern);
    const group: PatternGroup = {
      key,
      template: key.slice(key.lastIndexOf('\n') + 1),
      patterns: inGroup,
      count: inGroup.reduce((sum, p) => sum + p.count, 0),
      series: inGroup[0].series.map((_, i) =>
        inGroup.reduce((sum, p) => sum + (p.series[i] ?? 0), 0),
      ),
    };
    for (const pattern of inGroup) groupOf.set(pattern, group);
  }

  const placed = new Set<PatternGroup>();
  return patterns.flatMap((pattern): (PatternTrend | PatternGroup)[] => {
    const group = groupOf.get(pattern);
    if (!group) return [pattern];
    if (placed.has(group)) return [];
    placed.add(group);
    return [group];
  });
};

export const isPatternGroup = (row: PatternTrend | PatternGroup): row is PatternGroup =>
  'patterns' in row;

/** The service most of the listed patterns are from, when a range has thousands an hour. */
export const manyPatternsHint = (
  distinct: number,
  hours: number,
  patterns: PatternTrend[],
): { service: string | null } | null => {
  if (distinct / Math.max(hours, 1) < MANY_PATTERNS_PER_HOUR) return null;
  const perService = new Map<string, number>();
  for (const service of patterns.flatMap((p) => p.services)) {
    perService.set(service, (perService.get(service) ?? 0) + 1);
  }
  const [service, count] = [...perService].sort((a, b) => b[1] - a[1])[0] ?? ['', 0];
  return { service: service && count > patterns.length / 2 ? service : null };
};

/** A word that can be a value: not a number, a placeholder or what happened. */
function isName(word: string): boolean {
  const bare = word.replace(/^[^\p{L}\p{N}<]+|[^\p{L}\p{N}>]+$/gu, '');
  return (
    /^\p{L}[\p{L}\p{M}'._@-]*$/u.test(bare) &&
    !EVENT_WORDS.has(bare.toLowerCase()) &&
    !/(?:ed|ing|error|exception)$/i.test(bare)
  );
}
