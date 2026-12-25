import type { RumFilter, RumFilterType, RumQuery, RumRange } from '../../../entity/rum';
import { countryName } from '../../webAnalytics/lib/format';

export const RANGES: { value: RumRange; label: string; text: string; hours: number }[] = [
  { value: '1h', label: '1h', text: 'last hour', hours: 1 },
  { value: '24h', label: '24h', text: 'last 24 hours', hours: 24 },
  { value: '7d', label: '7d', text: 'last 7 days', hours: 7 * 24 },
  { value: '30d', label: '30d', text: 'last 30 days', hours: 30 * 24 },
];

const rangeOf = (range: RumRange) => RANGES.find((r) => r.value === range) ?? RANGES[1];

export const rangeText = (range: RumRange): string => rangeOf(range).text;

/** Past 24 hours the numbers come from summaries, which can't be filtered. */
export const isLongRange = (range: RumRange): boolean => rangeOf(range).hours > 24;

/** One error or page can't be read with a filter past 24 hours: the server answers 400. */
export const isFilterRefused = (query: RumQuery, status: number | undefined): boolean =>
  status === 400 && !!query.filter && isLongRange(query.range);

export const FILTER_TYPES: { value: RumFilterType; label: string }[] = [
  { value: 'page', label: 'Page' },
  { value: 'browser', label: 'Browser' },
  { value: 'device', label: 'Device' },
  { value: 'country', label: 'Country' },
  { value: 'release', label: 'Release' },
];

/** A browser, device, country or release as shown; the server sends '' when it isn't known. */
export const valueLabel = (type: RumFilterType, value: string | null): string => {
  if (!value) return 'Unknown';
  return type === 'country' ? countryName(value) : value;
};

export const filterLabel = (filter: RumFilter): string =>
  `${FILTER_TYPES.find((t) => t.value === filter.type)?.label}: ${valueLabel(filter.type, filter.value)}`;

/** "Safari 26, phone, United Kingdom", from what is known. */
export const visitorText = (visitor: {
  browser: string;
  device: string;
  country?: string | null;
}): string =>
  [
    visitor.browser || 'Unknown browser',
    visitor.device.toLowerCase(),
    visitor.country && countryName(visitor.country),
  ]
    .filter(Boolean)
    .join(', ');
