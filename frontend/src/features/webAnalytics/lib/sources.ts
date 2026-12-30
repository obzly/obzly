import type { WebAnalyticsSource } from '../../../entity/webAnalytics';

/** The gaps that make a source leave some panels out. */
export const sourceGaps = (source: WebAnalyticsSource): string[] =>
  [
    source.hasReferrer && source.hasUserAgent ? '' : 'no referrer/browser',
    source.hasDuration ? '' : 'no response time',
    source.hasTls ? '' : 'no TLS',
    source.privateClients ? 'only private addresses' : '',
  ].filter(Boolean);

/** The keys counted when none is picked: all but those left out of totals (all when every one is). */
export const defaultSources = (sources: WebAnalyticsSource[]): string[] => {
  const counted = sources.filter((s) => s.countInTotals !== false);
  return (counted.length ? counted : sources).map((s) => s.key);
};

/** What to ask the backend for: [] when the picked keys are the default ones. */
export const sourceSelection = (sources: WebAnalyticsSource[], picked: string[]): string[] => {
  const usual = defaultSources(sources);
  return picked.length === usual.length && usual.every((key) => picked.includes(key)) ? [] : picked;
};

export const sourceLabel = (sources: WebAnalyticsSource[], selected: string[]): string => {
  if (sources.length === 0) return 'No sources yet';
  const keys = selected.length === 0 ? defaultSources(sources) : selected;
  const count = keys.length;
  if (count === sources.length)
    return `All ${sources.length} source${sources.length === 1 ? '' : 's'}`;
  if (count === 1) return sources.find((s) => s.key === keys[0])?.name ?? '1 source';
  return `${count} of ${sources.length} sources`;
};
