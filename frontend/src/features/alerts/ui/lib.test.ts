import { describe, expect, it } from 'vitest';

import {
  isRuleWaiting,
  isWaitingForHistory,
  managedRuleInfo,
  ruleSqlSummary,
  silenceMatchers,
} from './lib';

describe('managedRuleInfo', () => {
  it('names the feature that keeps each managed rule', () => {
    expect(managedRuleInfo({ managedBy: 'ai-budget:1' })?.label).toBe('Budget');
    expect(managedRuleInfo({ managedBy: 'cloud-cost:budget:1' })?.label).toBe('Cost');
    expect(managedRuleInfo({ managedBy: 'cloud-cost:anomalies:1' })?.label).toBe('Cost');
    expect(managedRuleInfo({ managedBy: 'cloud-posture:findings:1' })?.label).toBe('Posture');
    expect(managedRuleInfo({ managedBy: 'synthetics:check:1' })?.label).toBe('Synthetics');
  });

  it('is undefined for a rule nobody manages', () => {
    expect(managedRuleInfo({ managedBy: '' })).toBeUndefined();
    expect(managedRuleInfo({})).toBeUndefined();
  });
});

describe('silenceMatchers', () => {
  it('names a log pattern by its hash only, so the silence holds when new becomes spike', () => {
    const labels = { pattern_hash: 'p4', change: 'new', pattern: 'payment failed', team: 'pay' };
    expect(silenceMatchers({ ruleName: 'Patterns', labels })).toEqual([
      { name: 'alertname', value: 'Patterns' },
      { name: 'pattern_hash', value: 'p4' },
      { name: 'team', value: 'pay' },
    ]);
  });

  it('keeps every label of other alerts', () => {
    const labels = { change: 'v2', service: 'web' };
    expect(silenceMatchers({ ruleName: 'Errors', labels })).toHaveLength(3);
  });
});

describe('isWaitingForHistory', () => {
  it('tells a new project from a failure', () => {
    expect(isWaitingForHistory('waiting for more log history: there are not enough')).toBe(true);
    expect(isWaitingForHistory('query timed out')).toBe(false);
  });
});

describe('isRuleWaiting', () => {
  it('counts unread rows as waiting only before the first judgement', () => {
    const lastError = 'not evaluated: rows that arrived after 10:00:00 UTC could not be read yet';
    expect(isRuleWaiting({ lastError })).toBe(true);
    expect(isRuleWaiting({ lastError, lastEvalAt: '2026-01-01T10:00:00Z' })).toBe(false);
    expect(isRuleWaiting({ lastError: 'query timed out' })).toBe(false);
  });
});

describe('ruleSqlSummary', () => {
  it('puts the SQL on one line and shortens it', () => {
    expect(ruleSqlSummary('SELECT count(*) AS value\n  FROM logs')).toBe(
      'SELECT count(*) AS value FROM logs',
    );
    const summary = ruleSqlSummary(`SELECT '${'x'.repeat(100)}'`);
    expect(summary).toHaveLength(60);
    expect(summary.endsWith('…')).toBe(true);
  });
});
