import { describe, expect, it } from 'vitest';

import type { LogSampleRule } from '../../../entity/projects';
import type { NoisyPattern } from '../../../entity/query';
import {
  dayTrend,
  linesOf,
  noisyClauses,
  rankNoisy,
  ruleInEffect,
  sentPerDay,
  sourceClauses,
  sourceLabel,
  statsOf,
  withRuleRate,
  withoutRule,
} from './samplingRules';
import { parseSearchQuery } from './searchQueryParser';

const noisy = (values: Partial<NoisyPattern>): NoisyPattern => ({
  hash: 'a1',
  pattern: 'order <num> done',
  sample: 'order 1 done',
  service: 'web',
  source: 'web',
  level: 'info',
  count: 700,
  perDay: 100,
  ...values,
});

const stats = (rule: LogSampleRule, removed: number) => ({
  service: rule.service,
  level: rule.level,
  pattern: rule.pattern,
  matched: removed,
  removed,
  olderPattern: false,
  lastMatchedAt: '2026-12-30T10:00:00Z',
});

describe('sampling rules', () => {
  const broad: LogSampleRule = { service: 'web', level: 'info', rate: 0.1 };
  const older: LogSampleRule = { service: '', level: '', pattern: 'b2', rate: 0 };

  it('finds the rule that decides, also a broader one or one with an older hash', () => {
    const lines = linesOf(noisy({ hashes: ['a1', 'b2'] }));
    expect(ruleInEffect([broad, older], lines)).toBe(broad);
    expect(ruleInEffect([older, broad], lines)).toBe(older);
    expect(ruleInEffect([{ ...broad, service: 'jobs' }], lines)).toBeNull();
    expect(ruleInEffect([{ ...broad, level: 'INFO' }], lines)).not.toBeNull();
    expect(ruleInEffect([older], linesOf(noisy({ hashes: undefined })))).toBeNull();
  });

  it('matches lines without a service only by their workload or as such', () => {
    const lines = linesOf(noisy({ service: '', source: 'k8s_workload=web' }));
    expect(ruleInEffect([broad], lines)).toBeNull();
    expect(ruleInEffect([{ ...broad, service: 'k8s_workload=web' }], lines)).not.toBeNull();
    expect(ruleInEffect([{ ...broad, service: '' }], lines)).not.toBeNull();
  });

  it('tells how many lines are sent before a rule removes some', () => {
    const own: LogSampleRule = { service: 'web', level: 'info', pattern: 'a1', rate: 0.25 };
    expect(sentPerDay(100, null)).toBe(100);
    expect(sentPerDay(100, own, stats(own, 300))).toBe(400);
    // A broader rule's count has other lines too.
    expect(sentPerDay(100, broad, stats(broad, 90_000))).toBe(1000);
    expect(sentPerDay(5, older)).toBe(5);
  });

  it('compares the last day with the usual one', () => {
    expect(dayTrend({ perDay: 100, usualPerDay: 0 })?.text).toBe('new');
    expect(dayTrend({ perDay: 700, usualPerDay: 100 })?.text).toBe('×7.0');
    expect(dayTrend({ perDay: 0, usualPerDay: 100 })?.text).toBe('stopped');
    expect(dayTrend({ perDay: 120, usualPerDay: 100 })).toBeNull();
    expect(dayTrend({ perDay: 120 })).toBeNull();
  });

  it('ranks by lines or by stored size, stopped patterns last', () => {
    const chatty = noisy({ hash: 'chatty', perDay: 1000, bytesPerLine: 10 });
    const dumps = noisy({ hash: 'dumps', perDay: 50, bytesPerLine: 4000 });
    const stopped = noisy({ hash: 'stopped', perDay: 0 });
    const order = (measure: 'lines' | 'bytes') =>
      rankNoisy([stopped, chatty, dumps], measure, 100).map((n) => n.hash);
    expect(order('lines')).toEqual(['chatty', 'dumps', 'stopped']);
    expect(order('bytes')).toEqual(['dumps', 'chatty', 'stopped']);
  });

  it('opens the very lines in the search', () => {
    expect(noisyClauses(noisy({ source: 'my app' }))).toEqual([
      'pattern_hash:a1',
      'service_name="my app"',
      'level=info',
    ]);
    expect(sourceClauses('k8s_workload=checkout')).toEqual([
      '-service_name:*',
      'k8s_pod_name:checkout',
    ]);
    expect(sourceClauses('(no service)')).toEqual(['-service_name:*']);
    const node = parseSearchQuery(sourceClauses('k8s_workload=checkout').join(' AND '));
    expect(JSON.stringify(node)).toContain('"exists"');
    expect(JSON.stringify(node)).toContain('"not"');
  });

  it('names sources in words', () => {
    expect(['', '(no service)', 'k8s_workload=web', 'web'].map(sourceLabel)).toEqual([
      'any service',
      'no service',
      'web (workload)',
      'web',
    ]);
  });

  it('changes and removes one rule, keeping the order', () => {
    const rules = [older, broad];
    expect(withRuleRate(rules, broad, 0.5)).toEqual([older, { ...broad, rate: 0.5 }]);
    expect(withoutRule(rules, older)).toEqual([broad]);
    expect(() => withRuleRate([broad], older, 0.5)).toThrow('removed');
    expect(statsOf([stats(broad, 5)], broad)?.removed).toBe(5);
    expect(statsOf(null, broad)).toBeUndefined();
  });
});
