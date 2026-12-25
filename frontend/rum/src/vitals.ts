import { onLCP } from 'web-vitals/attribution/onLCP.js';
import { onCLS } from 'web-vitals/onCLS.js';
import { onFCP } from 'web-vitals/onFCP.js';
import { onINP } from 'web-vitals/onINP.js';
import { onTTFB } from 'web-vitals/onTTFB.js';

import { maskSelector } from './mask';

export type Vitals = Partial<
  Record<
    | 'lcp'
    | 'inp'
    | 'cls'
    | 'fcp'
    | 'ttfb'
    | 'lcpTtfb'
    | 'lcpDelay'
    | 'lcpLoad'
    | 'lcpRender'
    | 'lcpEl',
    number | string
  >
>;

export interface VitalsWatch {
  /** The app changed page without loading one: later paints and input aren't this view's. */
  freeze: () => void;
  /** The page came back from the back/forward cache and is measured again. */
  restart: () => void;
  /** What was measured since the page loaded, once. */
  take: () => Vitals | undefined;
}

type Metric = Parameters<Parameters<typeof onCLS>[0]>[0];
type LcpMetric = Parameters<Parameters<typeof onLCP>[0]>[0];

const describeLcp = ({ value, attribution }: LcpMetric): Vitals => {
  const lcp = Math.round(value);
  if (!attribution.navigationEntry) return { lcp };
  return {
    lcp,
    lcpTtfb: Math.round(attribution.timeToFirstByte),
    lcpDelay: Math.round(attribution.resourceLoadDelay),
    lcpLoad: Math.round(attribution.resourceLoadDuration),
    lcpRender: Math.round(attribution.elementRenderDelay),
    lcpEl: attribution.target ? maskSelector(attribution.target) : undefined,
  };
};

// Up to here INP is the slowest interaction, then their 98th percentile.
const FEW_INTERACTIONS = 50;

export const watchVitals = (): VitalsWatch => {
  let values: Vitals | undefined = {};
  let restored = false;
  let frozenAt = Infinity;
  // The largest paint so far, for a page left before web-vitals calls it final.
  let lcpSoFar: (() => Vitals) | undefined;
  // web-vitals looks at interactions in idle moments. A page being left gets
  // none, and the click that left it would be missing.
  let slowest: number | undefined;
  let interactions: PerformanceObserver | undefined;

  const noteSlowest = (entries: PerformanceEntryList) => {
    for (const { interactionId, startTime, duration } of entries as PerformanceEventTiming[]) {
      if (interactionId && startTime <= frozenAt) slowest = Math.max(slowest ?? 0, duration);
    }
  };
  const inpSoFar = (known?: number) => {
    if (interactions) noteSlowest(interactions.takeRecords());
    const { interactionCount } = performance as { interactionCount?: number };
    const isFew = interactionCount !== undefined && interactionCount < FEW_INTERACTIONS;
    if (slowest === undefined || (known !== undefined && !isFew)) return known;
    return Math.round(Math.max(slowest, known ?? 0));
  };

  const update = (metric: unknown, set: (values: Vitals) => void) => {
    const { entries, navigationType } = metric as Metric;
    if (!values || (navigationType === 'back-forward-cache') !== restored) return;
    // Judged by when it happened: the click that changed the page still counts.
    const happened = entries.length ? entries[entries.length - 1].startTime : 0;
    if (happened <= frozenAt) set(values);
  };

  // web-vitals needs this method, and its callbacks throw without it (before 2022).
  if ('findLast' in Array.prototype) {
    const every = { reportAllChanges: true };
    onLCP((metric) => update(metric, (v) => Object.assign(v, describeLcp(metric))));
    onLCP((metric) => {
      update(metric, () => {
        const measured = describeLcp(metric);
        const [entry] = metric.entries;
        lcpSoFar = () => {
          // web-vitals keeps quiet about a larger element painted at the same
          // time as a smaller one, but swaps the entry: the details are the
          // wrong element's then.
          const [latest] = metric.entries;
          const isReplaced = latest !== entry && latest?.startTime === entry?.startTime;
          return isReplaced ? { lcp: measured.lcp } : measured;
        };
      });
    }, every);
    onCLS(
      (metric) => update(metric, (v) => (v.cls = Math.round(metric.value * 10_000) / 10_000)),
      every,
    );
    onINP((metric) => update(metric, (v) => (v.inp = Math.round(metric.value))), every);
    if (window.PerformanceEventTiming && 'interactionId' in PerformanceEventTiming.prototype) {
      interactions = new PerformanceObserver((list) => noteSlowest(list.getEntries()));
      interactions.observe({ type: 'first-input', buffered: true });
      interactions.observe({ type: 'event', buffered: true, durationThreshold: 40 } as object);
    }
    onFCP((metric) => update(metric, (v) => (v.fcp = Math.round(metric.value))));
    onTTFB((metric) => {
      // web-vitals makes up a 0 for a restored page.
      if (metric.entries.length) update(metric, (v) => (v.ttfb = Math.round(metric.value)));
    });
  }

  return {
    freeze: () => {
      // Apps often redirect ("/" to "/home") before they show anything: still loading.
      if (!performance.getEntriesByName('first-contentful-paint').length) return;
      frozenAt = Math.min(frozenAt, performance.now());
    },
    restart: () => {
      values = {};
      restored = true;
      frozenAt = Infinity;
      lcpSoFar = undefined;
      interactions?.takeRecords();
      slowest = undefined;
    },
    take: () => {
      if (!values) return;
      const taken: Vitals = { ...(values.lcp === undefined && lcpSoFar?.()), ...values };
      const inp = inpSoFar(values.inp as number | undefined);
      if (inp !== undefined) taken.inp = inp;
      values = undefined;
      return Object.keys(taken).length ? taken : undefined;
    },
  };
};
