import dayjs from 'dayjs';
import timezone from 'dayjs/plugin/timezone';
import utc from 'dayjs/plugin/utc';
import { describe, expect, it } from 'vitest';

import { buildHeatmap } from './heatmap';

dayjs.extend(utc);
dayjs.extend(timezone);

describe('buildHeatmap', () => {
  const now = new Date(Date.UTC(2026, 10, 18, 14, 32)); // a Wednesday

  it('lays the last 7 days out by weekday and hour', () => {
    const map = buildHeatmap(
      [
        { hour: '2026-11-18T14:00:00Z', requests: 30 },
        { hour: '2026-11-18T03:00:00Z', requests: 1 },
        { hour: '2026-11-12T19:00:00Z', requests: 50 },
        { hour: '2026-11-01T19:00:00Z', requests: 999 }, // outside the 7 days
      ],
      now,
      'UTC',
    );
    expect(map.rows.map((r) => r.label)).toEqual(['Thu', 'Fri', 'Sat', 'Sun', 'Mon', 'Tue', 'Wed']);
    expect(map.rows[6].cells[14]).toBe(30);
    expect(map.rows[0].cells[19]).toBe(50);
    expect(map.max).toBe(50);
    expect(map.busiest).toEqual({ label: 'Thu', hour: 19 });
    expect(map.quietestHour).toBe(3);
    // Still to come, or not summarised: not a 0.
    expect(map.rows[6].cells[15]).toBeNull();
  });

  it('has no busiest or quietest hour without requests', () => {
    const map = buildHeatmap([], now, 'UTC');
    expect(map.busiest).toBeNull();
    expect(map.quietestHour).toBeNull();
  });

  it('names the quietest hour by its average, never one still to come', () => {
    const hours = Array.from({ length: 7 * 24 }, (_, i) => {
      const at = new Date(Date.UTC(2026, 10, 18, 14 - i));
      return { hour: at.toISOString(), requests: i === 0 ? 1 : at.getUTCHours() === 5 ? 90 : 100 };
    });
    // At 14:32 the hours from 15 on have a day less, and hour 14 has just begun.
    expect(buildHeatmap(hours, now, 'UTC').quietestHour).toBe(5);
    expect(buildHeatmap(hours, now, 'Asia/Kolkata').quietestHour).toBe(10);
  });

  it('follows the display time zone, over a clock change too', () => {
    const map = buildHeatmap(
      [{ hour: '2026-11-01T03:00:00Z', requests: 5 }],
      new Date('2026-11-04T04:30:00Z'), // 23:30 on the 3rd in New York
      'America/New_York',
    );
    expect(map.rows.map((r) => r.day)).toEqual([
      '2026-10-28',
      '2026-10-29',
      '2026-10-30',
      '2026-10-31',
      '2026-11-01',
      '2026-11-02',
      '2026-11-03',
    ]);
    expect(map.rows[3].cells[23]).toBe(5);
  });
});
