// Paging findings across Sites. A Site answers at most MAX_REQUEST findings per request, most
// severe first; several Sites' answers are merged in the order the Sites sort by.
import type { Finding, FindingsResponse } from '../../../entity/posture';
import type { CostSite, SiteOutcome } from '../../cost';
import { SEVERITIES, type SiteFinding } from './merge';

export const PAGE = 50;

/** The most findings a Site returns per request. */
export const MAX_REQUEST = 200;

/**
 * How far several Sites' findings can be paged: each needs everything up to the page, so the end
 * of a long list would take hundreds of requests. The filters reach the rest.
 */
export const MAX_MERGED = 5000;

const PARALLEL = 4;

/** What was read of each Site (by ID) for one set of filters, by offset. */
export type FindingsCache = Map<string, { total: number; chunks: Map<number, Finding[]> }>;

export type FetchFindings = (
  siteId: string,
  offset: number,
  limit: number,
) => Promise<FindingsResponse>;

export interface FindingsPage {
  total: number;
  /** How many of them the pager reaches. */
  reachable: number;
  findings: SiteFinding[];
  outcomes: SiteOutcome<unknown>[];
}

/** Microseconds since the epoch, like Postgres keeps them (Date.parse stops at milliseconds). */
const micros = (iso: string) => {
  const fraction = /\.(\d+)/.exec(iso)?.[1] ?? '';
  return (
    Math.floor(Date.parse(iso) / 1000) * 1_000_000 + Number(fraction.slice(0, 6).padEnd(6, '0'))
  );
};

/** The Site's order: most severe, then most recently seen, then ID. */
export const compareFindings = (a: Finding, b: Finding) =>
  SEVERITIES.indexOf(a.severity) - SEVERITIES.indexOf(b.severity) ||
  micros(b.lastSeen) - micros(a.lastSeen) ||
  (a.id < b.id ? -1 : a.id > b.id ? 1 : 0);

/** A Site's first `need` findings, asking only for what the cache doesn't have. */
const readUpTo = async (
  siteId: string,
  need: number,
  cache: FindingsCache,
  fetchFindings: FetchFindings,
) => {
  const load = async (offset: number) => {
    if (cache.get(siteId)?.chunks.has(offset)) return;
    const response = await fetchFindings(siteId, offset, MAX_REQUEST);
    const read = cache.get(siteId) ?? { total: 0, chunks: new Map<number, Finding[]>() };
    read.total = response.total;
    read.chunks.set(offset, response.findings);
    cache.set(siteId, read);
  };
  await load(0);
  const read = cache.get(siteId)!;
  const offsets: number[] = [];
  for (let offset = MAX_REQUEST; offset < Math.min(need, read.total); offset += MAX_REQUEST) {
    offsets.push(offset);
  }
  for (let i = 0; i < offsets.length; i += PARALLEL) {
    await Promise.all(offsets.slice(i, i + PARALLEL).map(load));
  }
  return {
    total: read.total,
    findings: [0, ...offsets].flatMap((offset) => read.chunks.get(offset) ?? []),
  };
};

/** One page (from 1) of the Sites' findings. A Site that fails is in outcomes, not in the page. */
export const loadFindingsPage = async (
  sites: CostSite[],
  page: number,
  cache: FindingsCache,
  fetchFindings: FetchFindings,
): Promise<FindingsPage> => {
  const single = sites.length === 1;
  const from = (page - 1) * PAGE;
  const outcomes: SiteOutcome<FindingsResponse>[] = await Promise.all(
    sites.map(async (site) => {
      try {
        const value = single
          ? await fetchFindings(site.siteId, from, PAGE)
          : await readUpTo(site.siteId, from + PAGE, cache, fetchFindings);
        return { site, value };
      } catch (reason) {
        return { site, error: (reason as Error).message };
      }
    }),
  );
  const total = outcomes.reduce((sum, outcome) => sum + (outcome.value?.total ?? 0), 0);
  const findings = outcomes.flatMap((outcome) =>
    (outcome.value?.findings ?? []).map((finding) => ({ ...finding, ...outcome.site })),
  );
  return {
    total,
    reachable: single ? total : Math.min(total, MAX_MERGED),
    findings: single ? findings : findings.sort(compareFindings).slice(from, from + PAGE),
    outcomes,
  };
};

const NOT_READ_DAYS = 30;

/** Whether an open finding is only as good as a read of over 30 days ago; the totals leave most out. */
export const isNotRead = (finding: Pick<Finding, 'status' | 'lastSeen'>, now: Date) =>
  finding.status === 'open' &&
  now.getTime() - new Date(finding.lastSeen).getTime() > NOT_READ_DAYS * 86_400_000;
