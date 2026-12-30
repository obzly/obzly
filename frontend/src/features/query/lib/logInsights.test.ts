import { describe, expect, it } from 'vitest';

import type { PatternTrend, PatternTrendsResponse } from '../../../entity/query';
import {
  comparedWith,
  explainHeadline,
  explainLift,
  firstSeenText,
  formatBytes,
  formatCount,
  formatRate,
  healthColor,
  healthMetric,
  healthTileFilter,
  isStrongLift,
  matchesPatternFilter,
  mixHex,
  patternSamplingScope,
  samplingPreview,
  samplingSuggestion,
  savingDaysText,
  sortTrends,
  stackPatterns,
  trendChangeBadge,
  withSampleRule,
} from './logInsights';

const trend = (overrides: Partial<PatternTrend>): PatternTrend => ({
  hash: 'h',
  pattern: 'p',
  sample: 's',
  level: 'info',
  services: [],
  count: 10,
  series: [5, 5],
  yesterday: 10,
  previousWeek: 70,
  change: '',
  ...overrides,
});

const status = { ok: '#00ff00', warn: '#ffff00', bad: '#ff0000', noData: '#cccccc' };

describe('logInsights', () => {
  it('formats counts and bytes, unknown as n/a', () => {
    expect(formatCount(812)).toBe('812');
    expect(formatCount(18240)).toBe('18 k');
    expect(formatCount(1.9e6)).toBe('1.9 M');
    expect(formatRate(12.4)).toBe('12 per second');
    expect(formatRate(0.21)).toBe('13 per minute');
    expect(formatRate(0.01)).toBe('36 per hour');
    expect(formatRate(0)).toBe('0 per second');
    expect(formatBytes(1.4 * 1024 ** 3)).toBe('1.4 GB');
    expect(formatBytes(600 * 1024 ** 2)).toBe('600 MB');
    expect(formatBytes(null)).toBe('n/a');
  });

  it('labels pattern changes', () => {
    expect(trendChangeBadge(trend({ change: 'new', yesterday: 0 }))).toEqual({
      text: 'new',
      tone: 'bad',
    });
    expect(
      trendChangeBadge(trend({ change: 'spike', count: 488, yesterday: 41, level: 'warn' })),
    ).toEqual({
      text: '×11.9',
      tone: 'warn',
    });
    expect(trendChangeBadge(trend({ change: 'drop', count: 1104, yesterday: 1920 })).text).toBe(
      '−43%',
    );
    expect(trendChangeBadge(trend({ count: 6410, yesterday: 5920 })).text).toBe('steady');
    expect(trendChangeBadge(trend({ count: 13, yesterday: 10 })).text).toBe('+30%');
    expect(trendChangeBadge(trend({ count: 3, yesterday: 0 })).text).toBe('no baseline');
  });

  it('filters and sorts patterns: changed first, then by lines', () => {
    const list = [
      trend({ hash: 'a', count: 100 }),
      trend({ hash: 'b', change: 'drop', count: 1 }),
      trend({ hash: 'c', change: 'new', count: 5 }),
      trend({ hash: 'd', change: 'spike', count: 50 }),
    ];
    expect(sortTrends(list).map((p) => p.hash)).toEqual(['c', 'd', 'b', 'a']);
    expect(list.filter((p) => matchesPatternFilter(p, 'spiking')).map((p) => p.hash)).toEqual([
      'd',
    ]);
    expect(list.filter((p) => matchesPatternFilter(p, 'all'))).toHaveLength(4);
  });

  it('stacks the biggest patterns and folds the rest into Other', () => {
    const response = {
      other: [1, 2],
      patterns: [
        trend({ hash: 'a', count: 10, series: [4, 6] }),
        trend({ hash: 'b', count: 3, series: [1, 2] }),
        trend({ hash: 'c', count: 0, series: [0, 0] }),
      ],
    } as PatternTrendsResponse;
    const stack = stackPatterns(response, 1);
    expect(stack.map((s) => s.hash)).toEqual(['a', null]);
    expect(stack[1].values).toEqual([2, 4]);
  });

  it('explains lift and builds a headline from real fields', () => {
    const field = {
      field: 'service_name',
      value: 'payments-api',
      current: 71,
      baseline: 0,
      currentShare: 0.71,
      baselineShare: 0,
    };
    expect(explainLift(field)).toBe('new');
    expect(explainLift({ ...field, baseline: 12, baselineShare: 0.12 })).toBe('×5.9');
    expect(explainHeadline([], [])).toBeNull();
    const summary = explainHeadline(
      [field],
      [
        {
          hash: 'x',
          pattern: '',
          sample: '',
          level: 'error',
          current: 5,
          baseline: 0,
          change: 'new',
          ratio: 1e9,
        },
      ],
    );
    expect(summary?.headline).toBe('Most of the extra lines carry service_name = payments-api.');
    expect(summary?.detail).toContain('1 message pattern is new.');
  });

  it('names what went missing when the range shrank', () => {
    const field = {
      field: 'service_name',
      value: 'jobs',
      current: 0,
      baseline: 300,
      currentShare: 0,
      baselineShare: 0.75,
    };
    const message = {
      hash: 'x',
      pattern: 'job <num> finished',
      sample: '',
      level: 'info',
      current: 0,
      baseline: 300,
      change: 'drop' as const,
      ratio: 0,
    };
    const summary = explainHeadline([field], [message], true);

    expect(summary?.headline).toBe('Most of the missing lines carried service_name = jobs.');
    expect(summary?.detail).toContain('The message "job <num> finished" went from 300 to 0 lines.');
    expect(explainLift(field)).toBe('gone');
    expect(isStrongLift(field)).toBe(true);
    // The message alone is an answer too.
    expect(explainHeadline([], [message], true)?.headline).toContain('job <num> finished');
  });

  it('says a pattern was seen before the range, not for how long', () => {
    const buckets = ['2026-12-21T10:00:00Z', '2026-12-21T10:05:00Z'];
    const seen = (overrides: Partial<PatternTrend>) =>
      firstSeenText(trend(overrides), buckets, (iso) => iso);
    // Its lines in the 7 days before can all be from yesterday.
    expect(seen({ previousWeek: 5, yesterday: 5 })).toBe('before this range');
    expect(seen({ previousWeek: 0, yesterday: 0, change: 'new', series: [0, 5] })).toBe(
      '2026-12-21T10:05:00Z',
    );
    expect(seen({ previousWeek: 0, yesterday: 0, count: 0, series: [0, 0] })).toBe('n/a');
  });

  it('compares with the expected lines and names the window they are from', () => {
    // 700 lines in the 7 days before are 100 for a day.
    expect(
      trendChangeBadge(trend({ change: 'spike', count: 400, yesterday: 0, expected: 100 })).text,
    ).toBe('×4.0');
    const day = 86_400_000;
    const to = Date.parse('2026-12-21T10:00:00Z');
    const iso = (ms: number) => new Date(ms).toISOString();
    const hours = { from: to - 3 * 3_600_000, to };
    expect(comparedWith({}, hours).earlier).toBe('24 h earlier');
    expect(
      comparedWith(
        { comparedFrom: iso(to - 14 * day), comparedTo: iso(to - 7 * day - 1) },
        { from: to - 7 * day, to },
      ).note,
    ).toBe('against the same time 7 days earlier');
    expect(
      comparedWith(
        { comparedFrom: iso(hours.from - 7 * day), comparedTo: iso(hours.from - 1) },
        hours,
      ).earlier,
    ).toBe('in the 7 days before');
    expect(comparedWith({ notEnoughHistory: true }, hours).note).toContain('not enough');
  });

  it('samples the lines its preview counts', () => {
    const range = { from: 0, to: 3 * 3_600_000 };
    const several = patternSamplingScope(
      { services: ['web', 'jobs'], count: 300 },
      range,
      'last 3 hours',
      false,
    );
    expect(several).toEqual({
      service: '',
      perDay: 2400,
      basis: 'the last 3 hours, scaled to a day,',
    });
    const one = patternSamplingScope(
      { services: ['web'], count: 300 },
      range,
      'last 3 hours',
      true,
    );
    expect(one.service).toBe('web');
    const scope = (workloads?: string[]) =>
      patternSamplingScope({ services: [], workloads, count: 300 }, range, 'last 3 hours', false);
    expect(scope(['checkout']).service).toBe('k8s_workload=checkout');
    expect(scope(['checkout', 'web']).service).toBe('');
    expect(scope().service).toBe('');
    expect(one.basis).toContain('match the search');
  });

  it('colours health tiles by error share and change, unknown as no data', () => {
    const tile = { name: 'w', total: 100, errors: 12, warnings: 8, previous: 0 };
    expect(healthMetric(tile, 'err')).toBe(12);
    expect(healthMetric(tile, 'warn')).toBe(20);
    expect(healthMetric(tile, 'chg')).toBeNull();
    expect(healthColor(null, 'chg', status)).toBe(status.noData);
    expect(healthColor(0, 'err', status)).toBe('#00ff00');
    expect(healthColor(4, 'err', status)).toBe('#ffff00');
    expect(healthColor(25, 'err', status)).toBe('#ff0000');
    expect(mixHex('#000000', '#ffffff', 0.5)).toBe('#808080');
  });

  it('suggests sampling by level and previews savings', () => {
    expect(samplingSuggestion({ level: 'error' }).keep).toBeNull();
    expect(samplingSuggestion({ level: 'debug' }).keep).toBe(0);
    expect(samplingSuggestion({ level: 'info' }).keep).toBe(10);
    // Health checks go first; one that fails is worth reading.
    const check = (status: string) => `<ip> - - [<ts>] "GET <health>" ${status}`;
    expect(samplingSuggestion({ level: 'info', pattern: check('2xx') }).keep).toBe(0);
    expect(samplingSuggestion({ level: 'info', pattern: check('5xx') }).keep).toBeNull();
    expect(samplingSuggestion({ level: 'error', pattern: check('2xx') }).keep).toBeNull();
    // Every info log of the service, not one kind of message.
    const keysOnly = '{\n  "level": "info",\n  "msg":<str>,\n  "user":<str>\n}';
    expect(samplingSuggestion({ level: 'info', pattern: keysOnly }).keep).toBeNull();
    // Ingest keeps these whatever a rule says.
    for (const pattern of ['"GET <path>" 5xx', 'panic: <str>', 'java.lang.IllegalStateException']) {
      expect(samplingSuggestion({ level: 'info', pattern }).keep).toBeNull();
    }
    const steady = { sentPerDay: 1000, storedPerDay: 1000 };
    expect(samplingPreview(steady, 10, 100)).toEqual({ keptPerDay: 100, savedBytes: 2_700_000 });
    expect(samplingPreview(steady, 10, 0).savedBytes).toBeNull();
  });

  it('counts savings over no more days than logs are kept', () => {
    const steady = { sentPerDay: 1000, storedPerDay: 1000 };
    expect(samplingPreview(steady, 0, 1, 7).savedBytes).toBe(7000);
    expect(samplingPreview(steady, 0, 1, 180).savedBytes).toBe(30_000);
    expect(samplingPreview(steady, 0, 1, 0).savedBytes).toBe(30_000);
    expect(savingDaysText(7)).toBe('at 7 days retention');
    expect(savingDaysText(180)).toBe('over 30 days');
    expect(savingDaysText()).toBe('over 30 days');
  });

  it('saves only what is stored now', () => {
    // A rule keeps half already: 10% of the 1,000 sent is 400 less than the 500 stored.
    const halved = { sentPerDay: 1000, storedPerDay: 500 };
    expect(samplingPreview(halved, 10, 1, 1)).toEqual({ keptPerDay: 100, savedBytes: 400 });
    expect(samplingPreview(halved, 100, 1, 1).savedBytes).toBe(0);
  });

  it('puts a pattern rule first, replacing the same one', () => {
    const rules = [
      { service: '', level: 'info', rate: 0.5 },
      { service: 'web', level: 'info', pattern: 'abc', rate: 0.25 },
    ];
    const next = withSampleRule(rules, {
      service: 'web',
      level: 'info',
      pattern: 'abc',
      rate: 0.1,
    });
    expect(next).toEqual([
      { service: 'web', level: 'info', pattern: 'abc', rate: 0.1 },
      { service: '', level: 'info', rate: 0.5 },
    ]);
  });

  it('builds a health tile filter, skipping placeholder names', () => {
    expect(healthTileFilter('k8s', 'shop', 'checkout').clauses).toEqual([
      'k8s_namespace_name=shop',
      'k8s_pod_name:checkout',
    ]);
    expect(healthTileFilter('k8s', '(outside Kubernetes)', 'cron').clauses).toEqual([
      'service_name=cron',
    ]);
    expect(healthTileFilter('host', 'node a', '(unknown)').clauses).toEqual(['host_name="node a"']);
    expect(healthTileFilter('service', 'all services', 'web').node).toEqual({
      type: 'condition',
      condition: { field: 'service_name', operator: 'equals', value: 'web' },
    });
  });
});
