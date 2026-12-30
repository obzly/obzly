// Weekday × hour grid of requests from hourly counts, in the display time zone.
import { formatInTimezone } from '../../../shared/time';

export interface LocalHour {
  /** A key per calendar day, e.g. "2026-11-18". */
  day: string;
  hour: number;
}

export interface HeatmapRow {
  day: string;
  label: string;
  /** Requests per hour; null for an hour still to come or not summarised. */
  cells: (number | null)[];
}

export interface Heatmap {
  rows: HeatmapRow[];
  max: number;
  busiest: { label: string; hour: number } | null;
  /** The hour with the fewest requests on average, of whole hours. */
  quietestHour: number | null;
}

export const localHour = (date: Date, timezone: string): LocalHour => {
  const [day, hour] = formatInTimezone(date, 'YYYY-MM-DD H', timezone).split(' ');
  return { day, hour: Number(hour) };
};

/** The last 7 calendar days (oldest first) up to now, each with 24 hourly cells. */
export const buildHeatmap = (
  hours: { hour: string; requests: number }[],
  now: Date,
  timezone: string,
): Heatmap => {
  const current = localHour(now, timezone);
  // Calendar days, as a day with a clock change isn't 24 hours.
  const [year, month, date] = current.day.split('-').map(Number);
  const rows: HeatmapRow[] = [6, 5, 4, 3, 2, 1, 0].map((back) => {
    const day = new Date(Date.UTC(year, month - 1, date - back));
    return {
      day: day.toISOString().slice(0, 10),
      label: day.toLocaleDateString('en-US', { weekday: 'short', timeZone: 'UTC' }),
      cells: new Array<number | null>(24).fill(null),
    };
  });
  const byDay = new Map(rows.map((row) => [row.day, row]));
  // The hour in progress would look quiet at its start.
  let open: LocalHour | null = null;
  for (const item of hours) {
    const start = new Date(item.hour);
    const local = localHour(start, timezone);
    if (start.getTime() + 3_600_000 > now.getTime()) open = local;
    const row = byDay.get(local.day);
    if (row) row.cells[local.hour] = (row.cells[local.hour] ?? 0) + item.requests;
  }
  let max = 0;
  let busiest: Heatmap['busiest'] = null;
  const perHour = Array.from({ length: 24 }, () => ({ sum: 0, days: 0 }));
  for (const row of rows) {
    row.cells.forEach((value, hour) => {
      if (value === null) return;
      if (value > max) {
        max = value;
        busiest = { label: row.label, hour };
      }
      if (row.day === open?.day && hour === open.hour) return;
      perHour[hour].sum += value;
      perHour[hour].days++;
    });
  }
  let quietestHour: number | null = null;
  let least = Infinity;
  perHour.forEach(({ sum, days }, hour) => {
    if (days > 0 && sum / days < least) {
      least = sum / days;
      quietestHour = hour;
    }
  });
  return { rows, max, busiest, quietestHour: max > 0 ? quietestHour : null };
};
