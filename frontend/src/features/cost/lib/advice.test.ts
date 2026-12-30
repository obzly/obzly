import { describe, expect, it } from 'vitest';

import type { CostRecommendation, Plan, PurchaseOption } from '../../../entity/cost';
import {
  defaultOption,
  doneCounts,
  doneText,
  howToBuy,
  isActive,
  mergeRecommendations,
  oncePerResource,
  openChangesText,
  paybackText,
  totalsByCurrency,
} from './advice';

const rec = (overrides: Partial<CostRecommendation>): CostRecommendation => ({
  key: 'k',
  projectId: 'p',
  connectionName: 'Contoso-Payer',
  provider: 'aws',
  source: 'compute_optimizer',
  kind: 'rightsizing',
  account: '111122223333',
  region: 'eu-west-1',
  resourceKey: 'arn:aws:ec2:eu-west-1:111122223333:instance/i-0a1',
  resourceName: 'web-1',
  resourceType: 'aws_ec2_instance',
  action: 'Change m5.2xlarge to m5.xlarge',
  currency: 'USD',
  monthlySavings: 100,
  savingsBasis: 'provider',
  effort: 'low',
  risk: 'low',
  evidence: {},
  status: 'open',
  ...overrides,
});

const option = (overrides: Partial<PurchaseOption>): PurchaseOption => ({
  term: '1y',
  payment: 'no_upfront',
  offered: true,
  hourlyCommitment: 2,
  upfront: 0,
  monthlyRecurring: 1460,
  monthlySavings: 500,
  savingsPercent: 25,
  breakEvenMonths: 0,
  averageUtilization: 97,
  coveragePercent: 0,
  lines: [],
  labels: [],
  ...overrides,
});

describe('cost advice', () => {
  it('adds savings per currency and keeps unknown ones apart, never as zero', () => {
    const { totals, unknown } = totalsByCurrency(
      [
        rec({ monthlySavings: 100 }),
        rec({ monthlySavings: 40.5 }),
        rec({ monthlySavings: 90, currency: 'EUR' }),
        rec({ monthlySavings: null, currency: '' }),
      ],
      (item) => item.monthlySavings,
      (item) => item.currency,
    );
    expect(totals).toEqual([
      { currency: 'USD', amount: 140.5, count: 2 },
      { currency: 'EUR', amount: 90, count: 1 },
    ]);
    expect(unknown).toBe(1);
  });

  it('keeps the largest saving per resource and project, and an unknown one only on its own', () => {
    const kept = oncePerResource(
      [
        rec({ key: 'a', monthlySavings: 70 }),
        rec({ key: 'b', monthlySavings: 140 }),
        rec({ key: 'c', monthlySavings: null }),
        rec({ key: 'd', projectId: 'q', monthlySavings: 5 }),
        rec({ key: 'e', resourceKey: 'vol-0b2', monthlySavings: null }),
        rec({ key: 'f', resourceKey: 'vol-0c3', stale: true }),
      ],
      (item) => item.monthlySavings,
    );
    expect(kept.map((item) => item.key)).toEqual(['b', 'd', 'e']);
  });

  it('says how many open changes affect a reservation', () => {
    expect(openChangesText(1)).toContain('1 open or planned change affects');
    expect(openChangesText(3)).toContain('3 open or planned changes affect');
  });

  it('counts every done item once, whatever is known of its saving', () => {
    const items = [
      rec({}),
      rec({ key: 'a', status: 'done', realizedMonthly: 90 }),
      rec({ key: 'b', status: 'done', currency: '', monthlySavings: null }),
      rec({ key: 'c', status: 'done', measuredAt: '2026-11-20T00:00:00Z' }),
      rec({ key: 'd', status: 'done', currency: 'EUR', realizedMonthly: 5 }),
    ];
    expect(doneText(doneCounts(items))).toBe(
      '2 measured, 1 waiting for cost data, 1 without enough cost data',
    );
    const inDollars = doneCounts(items, 'USD');
    expect(inDollars).toMatchObject({ done: 4, measured: 1, otherCurrency: 1 });
    expect(doneText(inDollars)).toContain('1 measured in another currency');
    expect(doneText(doneCounts([]))).toBe('');
  });

  it('merges Sites, labelling each item with its Site, and skips Sites that failed', () => {
    const site = { siteId: 'eu', siteName: 'Europe' };
    const merged = mergeRecommendations([
      { site, value: { items: [rec({})], sections: [] } },
      { site: { siteId: 'us', siteName: 'US' }, error: 'unreachable' },
    ]);
    expect(merged.items).toHaveLength(1);
    expect(merged.items[0].siteName).toBe('Europe');
  });

  it('treats open and planned as to do', () => {
    expect(isActive(rec({ status: 'planned' }))).toBe(true);
    expect(isActive(rec({ status: 'dismissed' }))).toBe(false);
  });

  it('starts the planner on the lowest-risk option and says when it pays back', () => {
    const plan = {
      type: 'compute_sp',
      connectionName: 'Contoso-Payer',
      options: [
        option({ term: '3y', payment: 'all_upfront', labels: ['most_savings'] }),
        option({ labels: ['lowest_risk'] }),
      ],
    } as unknown as Plan;
    expect(defaultOption(plan)?.term).toBe('1y');
    expect(paybackText(option({}))).toBe('saves from month 1');
    expect(paybackText(option({ upfront: 6000, breakEvenMonths: 3.2 }))).toBe(
      'pays back in month 4',
    );
    expect(howToBuy(plan, option({ commitment: '2.00 an hour' })).join(' ')).toContain('2.00 USD');
  });
});
