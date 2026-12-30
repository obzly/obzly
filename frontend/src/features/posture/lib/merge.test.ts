import { describe, expect, it } from 'vitest';

import type { Finding, PostureSummary } from '../../../entity/posture';
import { fillRemediation, mergeSummary, mergeTrends } from './merge';

const site = (siteId: string) => ({ siteId, siteName: siteId });

const summary = (
  passed: number,
  failed: number,
  source: 'native' | 'baseline',
): PostureSummary => ({
  standards: [
    {
      standard: 'aws-fsbp',
      name: 'AWS FSBP',
      passed,
      failed,
      evaluated: passed + failed,
      percent: 0,
      sources: [source],
      reason: source === 'native' ? 'Security Hub in every scanned region' : undefined,
      trend: [{ day: '2026-11-10', percent: (passed / (passed + failed)) * 100 }],
    },
  ],
  open: { high: failed },
  suppressed: 1,
  resolved30d: 2,
  coverage: { native: 1, fallback: 0, baseline: 0, notCovered: 1, stale: 0 },
  lastScanAt: '2026-11-10T10:00:00Z',
});

describe('merging posture across Sites', () => {
  it('adds controls up, recomputes the percent and marks mixed sources', () => {
    const merged = mergeSummary([
      { site: site('a'), value: summary(3, 1, 'native') },
      { site: site('b'), value: summary(1, 3, 'baseline') },
      { site: site('c'), error: 'unavailable' },
    ]);
    const fsbp = merged.standards[0];
    expect([fsbp.passed, fsbp.failed, fsbp.evaluated, fsbp.percent]).toEqual([4, 4, 8, 50]);
    expect(fsbp.sources).toEqual(['baseline', 'native']);
    expect(fsbp.reason).toBe('Security Hub in every scanned region');
    expect(fsbp.trend).toEqual([{ day: '2026-11-10', percent: 50 }]);
    expect(merged.open).toEqual({ high: 4 });
    expect(merged.coverage.notCovered).toBe(2);
    expect(merged.notRead).toBeUndefined();
    expect(
      mergeSummary([
        { site: site('a'), value: { ...summary(3, 1, 'native'), notRead: 5 } },
        { site: site('b'), value: summary(1, 3, 'baseline') },
      ]).notRead,
    ).toBe(5);
  });

  it("names each Site's reason when several give one", () => {
    const merged = mergeSummary([
      { site: site('eu'), value: summary(3, 1, 'native') },
      { site: site('us'), value: summary(2, 1, 'native') },
    ]);
    expect(merged.standards[0].reason).toBe(
      'eu: Security Hub in every scanned region; us: Security Hub in every scanned region',
    );
  });

  it("adds the controls up in the trend, each Site's latest by that day", () => {
    const withTrend = (trend: PostureSummary['standards'][number]['trend']) => {
      const value = summary(3, 1, 'native');
      value.standards[0].trend = trend;
      return value;
    };
    const point = (day: string, passed: number, evaluated: number) => ({
      day,
      percent: (passed / evaluated) * 100,
      passed,
      evaluated,
    });
    const merged = mergeSummary([
      {
        site: site('a'),
        value: withTrend([point('2026-11-08', 90, 100), point('2026-11-10', 90, 100)]),
      },
      {
        site: site('b'),
        value: withTrend([point('2026-11-09', 1, 10), point('2026-11-10', 5, 10)]),
      },
    ]);
    expect(merged.standards[0].trend!.map(({ day, percent }) => [day, percent])).toEqual([
      ['2026-11-08', 90],
      ['2026-11-09', 82.7],
      ['2026-11-10', 86.4],
    ]);
  });

  it('adds trend counts and scores, averaging those of Sites that only send percents', () => {
    const period = (
      open: number,
      score: number,
      scoreCounts?: Record<string, { passed: number; evaluated: number }>,
    ) => ({
      periods: [
        {
          key: '2026-11',
          from: '2026-11-01',
          to: '2026-11-10',
          open: { high: open },
          opened: 1,
          resolved: 1,
          scores: { 'aws-fsbp': score },
          scoreCounts,
        },
      ],
    });
    const merged = mergeTrends([
      { site: site('a'), value: period(2, 80) },
      { site: site('b'), value: period(3, 60) },
    ]);
    expect(merged.periods[0]).toMatchObject({
      open: { high: 5 },
      opened: 2,
      resolved: 2,
      scores: { 'aws-fsbp': 70 },
    });
    const counted = mergeTrends([
      { site: site('a'), value: period(2, 80, { 'aws-fsbp': { passed: 80, evaluated: 100 } }) },
      { site: site('b'), value: period(3, 60, { 'aws-fsbp': { passed: 6, evaluated: 10 } }) },
    ]);
    expect(counted.periods[0].scores).toEqual({ 'aws-fsbp': 78.2 });
  });

  it('fills remediation placeholders from the finding', () => {
    const finding = {
      resourceKey: 'arn:aws:ec2:eu-west-1:111122223333:security-group/sg-0abc',
      region: 'eu-west-1',
      evidence: { name: 'sg-0abc' },
    } as unknown as Finding;
    expect(fillRemediation('--region {region} --group-id {name} -g {resourceGroup}', finding)).toBe(
      '--region eu-west-1 --group-id sg-0abc -g <resource group>',
    );
  });
});
