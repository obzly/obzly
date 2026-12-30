// Pure formatting for the Web analytics view. Times are in the display time zone.
import type { WebAnalyticsComparison } from '../../../entity/webAnalytics';
import { UTC_TIMEZONE, formatInTimezone } from '../../../shared/time';

/** "2.41 M", "18.4 k", "912": compact counts as the board shows them. */
export const formatCount = (n: number): string => {
  if (n >= 1e9) return `${(n / 1e9).toFixed(2)} B`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(2)} M`;
  if (n >= 1e4) return `${(n / 1e3).toFixed(1)} k`;
  return Math.round(n).toLocaleString('en-US');
};

/** Response body bytes as KB/MB/GB/TB (binary). */
export const formatBytes = (bytes: number): string => {
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  if (unit === 0) return `${Math.round(value)} B`;
  return `${value >= 100 ? value.toFixed(0) : value.toFixed(1)} ${units[unit]}`;
};

/** A share (0–1) as a percent with one decimal, two below 1%. */
export const formatShare = (share: number): string => {
  if (!Number.isFinite(share)) return 'n/a';
  const percent = share * 100;
  return `${percent.toFixed(percent > 0 && percent < 1 ? 2 : 1)}%`;
};

export const formatMs = (ms: number): string =>
  ms >= 1000 ? `${(ms / 1000).toFixed(ms >= 10000 ? 0 : 2)} s` : `${Math.round(ms)} ms`;

let regionNames: Intl.DisplayNames | null | undefined;

/** An ISO country code's English name; "??" is a database miss. */
export const countryName = (code: string): string => {
  if (code === '??' || !code) return 'Unknown';
  if (regionNames === undefined) {
    try {
      regionNames = new Intl.DisplayNames(['en'], { type: 'region' });
    } catch {
      regionNames = null;
    }
  }
  try {
    return regionNames?.of(code.toUpperCase()) ?? code;
  } catch {
    return code;
  }
};

export type RangePreset = '15m' | '1h' | '24h' | '7d' | '30d';

export const RANGE_PRESETS: { value: RangePreset; label: string; text: string; ms: number }[] = [
  { value: '15m', label: '15m', text: 'last 15 minutes', ms: 15 * 60_000 },
  { value: '1h', label: '1h', text: 'last hour', ms: 3_600_000 },
  { value: '24h', label: '24h', text: 'last 24 hours', ms: 86_400_000 },
  { value: '7d', label: '7d', text: 'last 7 days', ms: 7 * 86_400_000 },
  { value: '30d', label: '30d', text: 'last 30 days', ms: 30 * 86_400_000 },
];

export const rangeStart = (preset: RangePreset, now: Date): Date => {
  const found = RANGE_PRESETS.find((p) => p.value === preset) ?? RANGE_PRESETS[2];
  return new Date(now.getTime() - found.ms);
};

/** Whether bars are whole days, which the backend counts in UTC. */
export const inUtcDays = (bucketSeconds: number): boolean => bucketSeconds >= 86_400;

/** "14:00", or "Wed 18" for buckets of a day, which are UTC days in every time zone. */
export const bucketLabel = (iso: string, bucketSeconds: number, timezone: string): string => {
  if (inUtcDays(bucketSeconds)) return formatInTimezone(iso, 'ddd D', UTC_TIMEZONE);
  return formatInTimezone(iso, bucketSeconds >= 21_600 ? 'ddd HH:mm' : 'HH:mm', timezone);
};

/** Up to five evenly spaced axis labels for a series. */
export const axisLabels = (starts: string[], bucketSeconds: number, timezone: string): string[] => {
  if (starts.length === 0) return [];
  if (starts.length <= 5) return starts.map((s) => bucketLabel(s, bucketSeconds, timezone));
  const last = starts.length - 1;
  return [0, 1, 2, 3, 4].map((i) =>
    bucketLabel(starts[Math.round((i * last) / 4)], bucketSeconds, timezone),
  );
};

/** "18 Nov 14:00": where a report really starts. */
export const dateTime = (iso: string, timezone: string): string =>
  formatInTimezone(iso, 'D MMM HH:mm', timezone);

/** "13:04". */
export const clockTime = (iso: string, timezone: string): string =>
  formatInTimezone(iso, 'HH:mm', timezone);

/** "13:04–15:00", with dates when it isn't within one day. */
export const timeSpan = (from: string, to: string, timezone: string): string => {
  const day = (iso: string) => formatInTimezone(iso, 'YYYY-MM-DD', timezone);
  const format = day(from) === day(to) ? clockTime : dateTime;
  return `${format(from, timezone)}–${format(to, timezone)}`;
};

/** What the changes on the tiles compare; undefined for a Site of a release that doesn't say. */
export const comparisonNote = (
  comparison: WebAnalyticsComparison | null | undefined,
  timezone: string,
): string | undefined => {
  if (comparison === undefined) return undefined;
  if (comparison === null)
    return 'No changes are shown: too little of this range and the one before it can be compared.';
  const { from, to, previousFrom, previousTo, hours } = comparison;
  const days = [from, to, previousFrom, previousTo].map((iso) =>
    formatInTimezone(iso, 'YYYY-MM-DD', timezone),
  );
  const format = days.every((day) => day === days[0]) ? clockTime : dateTime;
  const now = `${format(from, timezone)}–${format(to, timezone)}`;
  const before = `${format(previousFrom, timezone)}–${format(previousTo, timezone)}`;
  if (hours === 0) return `Changes compare ${now} with ${before}.`;
  const span = Math.round((Date.parse(to) - Date.parse(from)) / 3_600_000);
  const some =
    hours < span ? ` (${hours} of ${span}; the others aren’t summarised on both sides)` : '';
  return `Changes compare the whole hours ${now} with the same hours before, ${before}${some}.`;
};
