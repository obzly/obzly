import dayjs from 'dayjs';
import timezone from 'dayjs/plugin/timezone';
import utc from 'dayjs/plugin/utc';
import { describe, expect, it } from 'vitest';

import type { WebAnalyticsTotals } from '../../../entity/webAnalytics';
import {
  axisLabels,
  bucketLabel,
  comparisonNote,
  countryName,
  formatBytes,
  formatCount,
  formatMs,
  formatShare,
  timeSpan,
} from './format';

dayjs.extend(utc);
dayjs.extend(timezone);

describe('formatCount', () => {
  it('compacts like the board', () => {
    expect(formatCount(912)).toBe('912');
    expect(formatCount(9999)).toBe('9,999');
    expect(formatCount(18_400)).toBe('18.4 k');
    expect(formatCount(2_410_000)).toBe('2.41 M');
    expect(formatCount(3_200_000_000)).toBe('3.20 B');
  });
});

describe('formatBytes', () => {
  it('uses binary units', () => {
    expect(formatBytes(512)).toBe('512 B');
    expect(formatBytes(1536)).toBe('1.5 KB');
    expect(formatBytes(186 * 1024 ** 3)).toBe('186 GB');
  });
});

describe('formatShare and formatMs', () => {
  it('keeps small shares readable', () => {
    expect(formatShare(0.842)).toBe('84.2%');
    expect(formatShare(0.0023)).toBe('0.23%');
    expect(formatShare(Number.NaN)).toBe('n/a');
    expect(formatMs(312.4)).toBe('312 ms');
    expect(formatMs(1500)).toBe('1.50 s');
  });
});

describe('countryName', () => {
  it('names ISO codes and the database miss', () => {
    expect(countryName('DE')).toBe('Germany');
    expect(countryName('??')).toBe('Unknown');
  });
});

describe('axisLabels', () => {
  it('picks five evenly spaced buckets', () => {
    const starts = Array.from({ length: 24 }, (_, i) =>
      new Date(Date.UTC(2026, 10, 18, i)).toISOString(),
    );
    expect(axisLabels(starts, 3600, 'UTC')).toHaveLength(5);
    expect(axisLabels([], 3600, 'UTC')).toEqual([]);
  });
});

describe('bucketLabel', () => {
  it('names a day bar by its UTC day in every time zone', () => {
    for (const zone of ['UTC', 'America/New_York', 'Asia/Kolkata']) {
      expect(bucketLabel('2026-11-18T00:00:00Z', 86_400, zone)).toBe('Wed 18');
    }
  });

  it('shows shorter buckets in the display time zone, with minutes', () => {
    expect(bucketLabel('2026-11-18T00:00:00Z', 3600, 'America/New_York')).toBe('19:00');
    expect(bucketLabel('2026-11-18T00:00:00Z', 21_600, 'Asia/Kolkata')).toBe('Wed 05:30');
  });
});

describe('timeSpan', () => {
  it('has dates only when the ends are on different days', () => {
    expect(timeSpan('2026-11-18T10:00:00Z', '2026-11-18T14:00:00Z', 'UTC')).toBe('10:00–14:00');
    expect(timeSpan('2026-11-11T14:00:00Z', '2026-11-18T14:00:00Z', 'UTC')).toBe(
      '11 Nov 14:00–18 Nov 14:00',
    );
  });
});

describe('comparisonNote', () => {
  const totals = {} as WebAnalyticsTotals;
  const day = {
    from: '2026-11-17T15:00:00Z',
    to: '2026-11-18T14:00:00Z',
    previousFrom: '2026-11-16T15:00:00Z',
    previousTo: '2026-11-17T14:00:00Z',
    hours: 23,
    current: totals,
    previous: totals,
  };

  it('names both windows', () => {
    expect(comparisonNote(day, 'UTC')).toBe(
      'Changes compare the whole hours 17 Nov 15:00–18 Nov 14:00 with the same hours before, ' +
        '16 Nov 15:00–17 Nov 14:00.',
    );
    // 00:00–23:00 of two days there: not "00:00–23:00 with 00:00–23:00".
    expect(comparisonNote(day, 'Asia/Tokyo')).toContain('18 Nov 00:00–18 Nov 23:00 with');
  });

  it('says when hours are left out', () => {
    expect(comparisonNote({ ...day, hours: 20 }, 'UTC')).toContain(
      '(20 of 23; the others aren’t summarised on both sides)',
    );
  });

  it('has clock times for less than 2 hours, and a reason without a comparison', () => {
    const hour = {
      ...day,
      from: '2026-11-18T13:35:00Z',
      to: '2026-11-18T14:35:00Z',
      previousFrom: '2026-11-18T12:35:00Z',
      previousTo: '2026-11-18T13:35:00Z',
      hours: 0,
    };
    expect(comparisonNote(hour, 'UTC')).toBe('Changes compare 13:35–14:35 with 12:35–13:35.');
    expect(comparisonNote(null, 'UTC')).toContain('No changes are shown');
    expect(comparisonNote(undefined, 'UTC')).toBeUndefined();
  });
});
