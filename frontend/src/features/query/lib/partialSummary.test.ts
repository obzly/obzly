import { describe, expect, it } from 'vitest';

import { partialSummary } from './partialSummary';

describe('partialSummary', () => {
  it('says how far a search got that ran out of time', () => {
    const summary = partialSummary({ logs: [], searchedThrough: '2026-12-25T12:00:00Z' }, 'here');
    expect(summary).toContain('stopped at its time limit, having searched back to Dec 2');
  });

  it('says that only the newest logs may be missing, not that the search stopped', () => {
    const summary = partialSummary({ logs: [] }, 'here');
    expect(summary).toContain('some logs of the last minutes could not be read in time');
    expect(summary).not.toContain('time limit');
  });
});
