import dayjs from 'dayjs';
import { describe, expect, it } from 'vitest';

import type { CheckStatus, HealthReplica, SiteHealth } from '../../../entity/system';
import {
  failingChecks,
  formatShare,
  healthAlertsNote,
  healthSummary,
  recentCrashes,
} from './health';

const health = (...statuses: CheckStatus[]): SiteHealth => ({
  status: 'ok',
  serviceMode: 'all',
  version: '1.3.1',
  checkedAt: '2026-12-13T12:00:00Z',
  checks: statuses.map((status, index) => ({
    id: String(index),
    title: `Check ${index}`,
    status,
    detail: '',
  })),
  replicas: [{} as HealthReplica],
});

describe('site health', () => {
  it('lists failing checks worst first', () => {
    const failing = failingChecks(health('ok', 'warning', 'critical', 'warning'));
    expect(failing.map((check) => check.id)).toEqual(['2', '1', '3']);
  });

  it('sums up a deployment', () => {
    expect(healthSummary(health('ok', 'ok'))).toBe('All 2 checks pass · 1 replica · v1.3.1');
    expect(healthSummary(health('ok', 'critical'))).toContain('1 of 2 checks needs attention');
    expect(healthSummary(health('warning', 'critical'))).toContain('2 of 2 checks need attention');
  });

  it('shows no share without a total', () => {
    expect(formatShare(50, 200)).toBe('25%');
    expect(formatShare(50, 0)).toBe('—');
  });

  it('counts only the last day of crashes', () => {
    const now = dayjs('2026-12-13T12:00:00Z');
    const replica = {
      crashes: ['2026-12-13T11:00:00Z', '2026-12-11T11:00:00Z', '2026-12-13T01:00:00Z'],
    } as HealthReplica;
    expect(recentCrashes(replica, now)).toEqual(['2026-12-13T01:00:00Z', '2026-12-13T11:00:00Z']);
    expect(recentCrashes({ crashes: null } as HealthReplica, now)).toEqual([]);
  });

  it('says who health alerts reach', () => {
    const ops = { id: '1', name: 'ops', kind: 'slack' };
    const quiet = { id: '2', name: 'quiet', kind: 'email', healthAlerts: false };
    const note = (
      mode: 'all' | 'custom' | 'none',
      channelIds: string[],
      channels: (typeof ops)[],
    ) => healthAlertsNote({ mode, channelIds, channels });

    expect(note('all', [], [])).toContain('No channel is open to all projects');
    expect(note('all', [], [ops, quiet])).toMatch(/^Now ops;/);
    expect(note('all', [], [quiet])).toContain('Every channel has Obzly health alerts turned off');
    expect(note('custom', ['2'], [ops, quiet])).toContain('nobody is notified');
    expect(note('custom', ['1', '2'], [ops, quiet])).toContain('Obzly (system) project');
    expect(note('none', [], [ops])).toContain('Obzly (system) project');
  });
});
