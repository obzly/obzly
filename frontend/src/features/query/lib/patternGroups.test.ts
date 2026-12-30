import { describe, expect, it } from 'vitest';

import type { PatternTrend } from '../../../entity/query';
import { groupSimilarPatterns, isPatternGroup, manyPatternsHint } from './patternGroups';

const NAMES = [
  ...['Ada', 'Grace', 'Alan', 'Edsger', 'Barbara', 'Donald'],
  ...['Margaret', 'Linus', 'Ken', 'Dennis', 'Radia', 'Frances'],
];

const trend = (pattern: string, overrides: Partial<PatternTrend> = {}): PatternTrend => ({
  hash: pattern,
  pattern,
  sample: pattern,
  level: 'info',
  services: ['checkout'],
  count: 2,
  series: [1, 1],
  yesterday: 0,
  previousWeek: 0,
  change: '',
  ...overrides,
});

const ordersOf = (names: string[], overrides: Partial<PatternTrend> = {}) =>
  names.map((name) => trend(`Order placed by ${name}`, overrides));

const groupsOf = (patterns: PatternTrend[]) =>
  groupSimilarPatterns(patterns).filter(isPatternGroup);

describe('groupSimilarPatterns', () => {
  it('Test_GroupSimilarPatterns_WhenOneWordDiffersOften_MakesOneRowInPlace', () => {
    const before = trend('Listening on port <num>');
    const after = trend('Payment <num> took <num>');
    const orders = ordersOf(NAMES);
    const rows = groupSimilarPatterns([before, ...orders, after]);

    expect(rows).toHaveLength(3);
    expect(rows[0]).toBe(before);
    expect(rows[1]).toMatchObject({
      template: 'Order placed by …',
      patterns: orders,
      count: 24,
      series: [12, 12],
    });
    expect(rows[2]).toBe(after);
  });

  it('Test_GroupSimilarPatterns_WhenFewerThanTenDiffer_KeepsEachRow', () => {
    const orders = ordersOf(NAMES.slice(0, 9));
    expect(groupSimilarPatterns(orders)).toEqual(orders);
  });

  it('Test_GroupSimilarPatterns_WhenLevelServiceOrChangeDiffers_KeepsThemApart', () => {
    for (const overrides of [
      { level: 'error' },
      { services: ['billing'] },
      { change: 'new' as const },
    ]) {
      const mixed = [...ordersOf(NAMES.slice(0, 6)), ...ordersOf(NAMES.slice(6), overrides)];
      expect(groupsOf(mixed)).toHaveLength(0);
    }
  });

  it('Test_GroupSimilarPatterns_WhenAWordTellsWhatHappened_LeavesItsPatternOut', () => {
    const outcomes = [
      'failed',
      'succeeded',
      'timeout',
      'ERROR',
      'ok',
      'cancelled,',
      '5xx',
      '<num>',
    ];
    const patterns = [...NAMES, ...outcomes].map((word) => trend(`Order for customer ${word}`));
    const [group] = groupsOf(patterns);
    expect(group.patterns.map((p) => p.pattern)).toEqual(
      NAMES.map((name) => `Order for customer ${name}`),
    );
    // Twelve outcomes are twelve events.
    const events = ['failed', 'succeeded', 'started', 'stopped', 'queued', 'retried'];
    const more = ['cancelled', 'refunded', 'shipped', 'packed', 'returned', 'expired'];
    expect(groupsOf([...events, ...more].map((e) => trend(`Order for customer ${e}`)))).toEqual([]);
  });

  it('Test_GroupSimilarPatterns_WhenShortOrMostlyPlaceholders_KeepsEachRow', () => {
    expect(groupsOf(NAMES.map((name) => trend(`Hello there ${name}`)))).toEqual([]);
    expect(groupsOf(NAMES.map((name) => trend(`<ts> <ip> <num> user ${name}`)))).toEqual([]);
  });

  it('Test_GroupSimilarPatterns_WhenTwoWordsDiffer_KeepsEachRow', () => {
    const patterns = NAMES.map((name, i) =>
      trend(`Order from ${name} sent by ${NAMES[(i + 1) % NAMES.length]}`),
    );
    expect(groupsOf(patterns)).toEqual([]);
  });
});

describe('manyPatternsHint', () => {
  it('Test_ManyPatternsHint_WhenThousandsAnHour_NamesTheServiceWithMost', () => {
    const patterns = [...ordersOf(NAMES), trend('Listening on port <num>', { services: ['web'] })];
    expect(manyPatternsHint(3200, 3, patterns)).toEqual({ service: 'checkout' });
    expect(manyPatternsHint(3200, 24, patterns)).toBeNull();
    expect(manyPatternsHint(200, 0.01, patterns)).toBeNull();
    expect(manyPatternsHint(3200, 1, [patterns[0], patterns[12]])).toEqual({ service: null });
  });
});
