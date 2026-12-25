export type WebVitalKey = 'lcp' | 'inp' | 'cls' | 'fcp' | 'ttfb';
export type VitalRating = 'good' | 'needs improvement' | 'poor';

/** Google's published limits: ms, except CLS, which is a score. Above `poor` is poor. */
export const WEB_VITALS: Record<
  WebVitalKey,
  { label: string; name: string; good: number; poor: number }
> = {
  lcp: { label: 'LCP', name: 'Largest Contentful Paint', good: 2500, poor: 4000 },
  inp: { label: 'INP', name: 'Interaction to Next Paint', good: 200, poor: 500 },
  cls: { label: 'CLS', name: 'Cumulative Layout Shift', good: 0.1, poor: 0.25 },
  fcp: { label: 'FCP', name: 'First Contentful Paint', good: 1800, poor: 3000 },
  ttfb: { label: 'TTFB', name: 'Time to First Byte', good: 800, poor: 1800 },
};

export const rateVital = (key: WebVitalKey, value: number): VitalRating => {
  const { good, poor } = WEB_VITALS[key];
  if (value <= good) return 'good';
  return value <= poor ? 'needs improvement' : 'poor';
};
