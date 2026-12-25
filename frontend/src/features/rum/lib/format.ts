import dayjs from 'dayjs';

import type { RumDist } from '../../../entity/rum';
import type { WebVitalKey } from '../../../shared/lib/webVitals';

export const NOT_REPORTED = 'Not reported';

export const formatNumber = (n: number): string => Math.round(n).toLocaleString('en-US');

/** "1 view", "2,100 views". */
export const counted = (n: number, thing: string): string =>
  `${formatNumber(n)} ${thing}${Math.round(n) === 1 ? '' : 's'}`;

/** "240 ms", "4.3 s": a load or response time. */
export const formatMs = (ms: number): string => {
  const rounded = Math.round(ms);
  return rounded < 1000 ? `${rounded} ms` : `${(ms / 1000).toFixed(1)} s`;
};

/** A vital as shown; null was never measured, so it is not 0. */
export const formatVital = (key: WebVitalKey, value: number | null): string => {
  if (value === null) return NOT_REPORTED;
  return key === 'cls' ? value.toFixed(2) : formatMs(value);
};

/** "41 s", "4 min 12 s", "1 h 5 min": how long a session lasted. */
export const formatLength = (ms: number): string => {
  const seconds = Math.max(0, Math.round(ms / 1000));
  if (seconds < 60) return `${seconds} s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes} min ${seconds % 60} s`;
  return `${Math.floor(minutes / 60)} h ${minutes % 60} min`;
};

/** part of total as a ratio, or null when there is nothing to divide by. */
export const ratio = (part: number, total: number): number | null =>
  total > 0 ? part / total : null;

export const formatPercent = (value: number | null): string => {
  if (value === null) return 'n/a';
  const percent = value * 100;
  if (percent > 0 && percent < 0.1) return '<0.1%';
  return `${percent.toFixed(1)}%`;
};

export interface Split {
  good: number;
  needsImprovement: number;
  poor: number;
}

/** Whole percents that add up to 100, or null when nothing was measured. */
export const splitPercents = (dist: RumDist): Split | null => {
  const counts = [dist.good, dist.needsImprovement, dist.poor];
  const total = counts.reduce((sum, count) => sum + count, 0);
  if (total <= 0) return null;
  const exact = counts.map((count) => (count / total) * 100);
  const whole = exact.map(Math.floor);
  let left = 100 - whole.reduce((sum, value) => sum + value, 0);
  // Largest remainder first, so rounding never loses or invents a percent.
  const order = [0, 1, 2].sort((a, b) => exact[b] - whole[b] - (exact[a] - whole[a]));
  for (const i of order) {
    if (left <= 0) break;
    whole[i]++;
    left--;
  }
  return { good: whole[0], needsImprovement: whole[1], poor: whole[2] };
};

/** Cuts text past max characters, keeping whole code points. */
export const shorten = (text: string, max: number): string => {
  const points = [...text];
  return points.length <= max ? text : `${points.slice(0, max - 1).join('')}…`;
};

/** "hourly", from the bucket the server chose. */
export const bucketText = (seconds: number): string => {
  if (seconds >= 86_400) return 'daily';
  if (seconds === 3600) return 'hourly';
  if (seconds > 3600) return `every ${Math.round(seconds / 3600)} hours`;
  const minutes = Math.max(1, Math.round(seconds / 60));
  return minutes === 1 ? 'every minute' : `every ${minutes} minutes`;
};

export const dateTime = (iso: string): string => dayjs(iso).format('D MMM HH:mm');
