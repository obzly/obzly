import type { BrowserResult, Probe } from '../../../entity/synthetics';
import { formatMs } from './format';

export type VitalKey = 'lcp' | 'fcp' | 'ttfb' | 'cls';
export type VitalRating = 'good' | 'needs improvement' | 'poor';

/** The Web Vitals a browser run reports, with Google's good and poor limits (ms; CLS is a score). */
export const VITALS: {
  key: VitalKey;
  label: string;
  name: string;
  good: number;
  poor: number;
}[] = [
  { key: 'lcp', label: 'LCP', name: 'Largest Contentful Paint', good: 2500, poor: 4000 },
  { key: 'fcp', label: 'FCP', name: 'First Contentful Paint', good: 1800, poor: 3000 },
  { key: 'ttfb', label: 'TTFB', name: 'Time to First Byte', good: 800, poor: 1800 },
  { key: 'cls', label: 'CLS', name: 'Cumulative Layout Shift', good: 0.1, poor: 0.25 },
];

export const rateVital = (key: VitalKey, value: number): VitalRating => {
  const vital = VITALS.find((item) => item.key === key)!;
  if (value <= vital.good) return 'good';
  return value <= vital.poor ? 'needs improvement' : 'poor';
};

export const formatVital = (key: VitalKey, value?: number): string => {
  if (value === undefined || Number.isNaN(value)) return '—';
  return key === 'cls' ? String(Math.round(value * 1000) / 1000) : formatMs(value);
};

export const vitalsOf = (page: BrowserResult): Partial<Record<VitalKey, number>> => ({
  lcp: page.lcpMs,
  fcp: page.fcpMs,
  ttfb: page.ttfbMs,
  cls: page.cls,
});

/**
 * The chosen locations where a browser monitor wouldn't run, as the server's noBrowserAt: no live
 * probe there has a browser. Chosen empty (every location) lists them only when none has one.
 */
export const locationsWithoutBrowser = (chosen: string[], probes: Probe[]): string[] => {
  const served = new Set(probes.filter((probe) => probe.browser).map((probe) => probe.location));
  if (chosen.length > 0) return chosen.filter((location) => !served.has(location));
  return served.size > 0 ? [] : [...new Set(probes.map((probe) => probe.location))];
};
