import { describe, expect, it } from 'vitest';

import type { RetentionPolicy } from '../../../entity/projects/model/RetentionPolicy';
import { changedMeanwhile, changedPolicies } from './retentionPolicies';

const policy = (signal: RetentionPolicy['signal']): RetentionPolicy => ({
  projectId: 'p',
  signal,
  retentionDays: 0,
  rollupDays: 0,
  sampleRate: 1,
  slowMs: 0,
  sampleRules: [],
});

describe('retention policies', () => {
  const saved = [policy('logs'), policy('traces'), policy('metrics')];
  const withRule = {
    ...policy('logs'),
    sampleRules: [{ service: 'web', level: 'info', rate: 0.1 }],
  };

  it('sends only the signals that changed', () => {
    const edited = saved.map((p) => (p.signal === 'traces' ? { ...p, retentionDays: 7 } : p));
    expect(changedPolicies(saved, edited).map((p) => p.signal)).toEqual(['traces']);
    expect(changedPolicies(saved, saved)).toEqual([]);
  });

  it('notices a rule a colleague added, but only for the signal being saved', () => {
    const latest = [withRule, saved[1], saved[2]];
    expect(changedMeanwhile(saved, latest, ['logs'])).toBe(true);
    expect(changedMeanwhile(saved, latest, ['traces'])).toBe(false);
  });

  it('ignores counts and the time of the last save', () => {
    const latest = [{ ...saved[0], updatedAt: '2026-12-30T10:00:00Z', sampleStats: [] }];
    expect(changedMeanwhile(saved, latest, ['logs'])).toBe(false);
    expect(changedPolicies(saved, latest)).toEqual([]);
  });
});
