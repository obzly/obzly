import { describe, expect, it } from 'vitest';

import type { IngestionHealth, IngestionSource } from '../../../../entity/projects';
import { cutNote, filterSources, healthCounts, needingAttention } from './ingestionSources';

const source = (
  name: string,
  health: IngestionHealth,
  lastSeen: string,
  perMinute = 0,
  signal: 'logs' | 'traces' | 'metrics' = 'logs',
): IngestionSource => ({
  id: name,
  name,
  identifiedBy: 'service',
  location: { cluster: 'contoso-prd' },
  health,
  firstSeen: '2026-11-01T00:00:00Z',
  lastSeen,
  signals: [
    { signal, health, firstSeen: '2026-11-01T00:00:00Z', lastSeen, recentCount: 1, perMinute },
  ],
});

const sources = [
  source('checkout', 'sending', '2026-11-18T10:00:00Z', 50),
  source('cart', 'sending', '2026-11-18T10:00:00Z', 900, 'traces'),
  source('legacy-batch', 'stopped', '2026-11-16T10:00:00Z'),
  source('billing', 'quiet', '2026-11-18T09:40:00Z'),
  source('old-cron', 'stopped', '2026-11-17T10:00:00Z'),
];

describe('ingestion sources', () => {
  it('counts sources per health', () => {
    expect(healthCounts({ sources })).toEqual({ sending: 2, quiet: 1, stopped: 2 });
  });

  it('counts and names the sources a long list leaves out', () => {
    const status = {
      sources,
      truncated: true,
      generatedAt: '2026-11-18T10:00:00Z',
      quietAfterMinutes: 5,
      stoppedAfterHours: 24,
      rateWindowMinutes: 15,
    };
    const totals = { sending: 2, quiet: 1430, stopped: 2 };
    expect(healthCounts({ ...status, totals })).toEqual(totals);
    expect(cutNote({ ...status, totals })).toBe('Listed: 1 of 1,430 quiet sources.');
    expect(cutNote(status)).toBe('Showing the most active sources only.');
    expect(cutNote({ ...status, totals, truncated: false })).toBeUndefined();
  });

  it('lists stopped first, then quiet, most recently lost first', () => {
    expect(needingAttention(sources).map((s) => s.name)).toEqual([
      'old-cron',
      'legacy-batch',
      'billing',
    ]);
  });

  it('filters by health, signal and text in the name or location', () => {
    const none = () => undefined;
    expect(filterSources(sources, 'stopped', 'all', '', none).map((s) => s.name)).toEqual([
      'legacy-batch',
      'old-cron',
    ]);
    expect(filterSources(sources, 'all', 'traces', '', none).map((s) => s.name)).toEqual(['cart']);
    expect(filterSources(sources, 'all', 'all', 'CONTOSO', none)).toHaveLength(5);
    expect(filterSources(sources, 'sending', 'all', 'check', none).map((s) => s.name)).toEqual([
      'checkout',
    ]);
  });
});
