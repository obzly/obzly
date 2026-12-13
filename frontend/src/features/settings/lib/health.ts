import dayjs from 'dayjs';

import type { CheckStatus, HealthCheck, HealthReplica, SiteHealth } from '../../../entity/system';

export const CHECK_PILL: Record<CheckStatus, { label: string; cls: string }> = {
  ok: { label: 'OK', cls: 'bg-[var(--v2-ok-soft)] text-[var(--v2-accent)]' },
  warning: { label: 'Warning', cls: 'bg-orange-500/15 text-[var(--v2-orange)]' },
  critical: { label: 'Critical', cls: 'bg-red-500/15 text-[var(--v2-red)]' },
};

const RANK: Record<CheckStatus, number> = { critical: 0, warning: 1, ok: 2 };

/** Worst first, else in the order the checks ran. */
export const sortChecks = (checks: HealthCheck[]): HealthCheck[] =>
  [...checks].sort((a, b) => RANK[a.status] - RANK[b.status]);

export const failingChecks = (health: SiteHealth): HealthCheck[] =>
  sortChecks(health.checks).filter((check) => check.status !== 'ok');

/** "2 of 14 checks need attention · 5 replicas · v1.3.1". */
export const healthSummary = (health: SiteHealth): string => {
  const failing = failingChecks(health).length;
  const replicas = health.replicas.length;
  return [
    failing === 0
      ? `All ${health.checks.length} checks pass`
      : `${failing} of ${health.checks.length} checks need${failing === 1 ? 's' : ''} attention`,
    `${replicas} replica${replicas === 1 ? '' : 's'}`,
    /^\d/.test(health.version) ? `v${health.version}` : health.version,
  ].join(' · ');
};

/** A share of total as a percentage; a dash when there is no total. */
export const formatShare = (used: number, total: number): string =>
  total > 0 ? `${Math.round((used / total) * 100)}%` : '—';

/** When the replica was killed over the last day, oldest first. */
export const recentCrashes = (replica: HealthReplica, now = dayjs()): string[] =>
  (replica.crashes ?? []).filter((at) => now.diff(dayjs(at), 'hour') < 24).sort();
