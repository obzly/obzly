import { describe, expect, it, vi } from 'vitest';

import type { Finding } from '../../../entity/posture';
import { type FindingsCache, MAX_MERGED, PAGE, isNotRead, loadFindingsPage } from './findings';
import { SEVERITIES } from './merge';

const site = (siteId: string) => ({ siteId, siteName: siteId });

/** A Site as the API answers: sorted, and never more than 200 per request. */
const fakeSite = (prefix: string, count: number) =>
  Array.from({ length: count }, (_, i) => ({
    id: `${prefix}${String(i).padStart(5, '0')}`,
    severity: SEVERITIES[Math.floor((i * 4) / count)],
    lastSeen: '2026-11-10T10:00:00.123456Z',
  })) as Finding[];

const server = (lists: Record<string, Finding[]>) =>
  vi.fn(async (siteId: string, offset: number, limit: number) => {
    if (!lists[siteId]) throw new Error('unavailable');
    return {
      total: lists[siteId].length,
      findings: lists[siteId].slice(offset, offset + Math.min(limit, 200)),
    };
  });

describe('paging findings', () => {
  it('shows every page of one Site, past the 200 a request returns', async () => {
    const list = fakeSite('a', 520);
    const fetchFindings = server({ a: list });
    const seen: string[] = [];
    for (let page = 1; page <= 11; page++) {
      const result = await loadFindingsPage([site('a')], page, new Map(), fetchFindings);
      expect(result.reachable).toBe(520);
      seen.push(...result.findings.map((finding) => finding.id));
    }
    expect(seen).toEqual(list.map((finding) => finding.id));
    expect(fetchFindings).toHaveBeenCalledTimes(11);
  });

  it('merges several Sites exactly, on every page, and asks for each part once', async () => {
    const lists = { a: fakeSite('a', 430), b: fakeSite('b', 90) };
    const fetchFindings = server(lists);
    const cache: FindingsCache = new Map();
    const seen: Finding[] = [];
    for (let page = 1; page <= 11; page++) {
      const result = await loadFindingsPage([site('a'), site('b')], page, cache, fetchFindings);
      expect(result.total).toBe(520);
      expect(result.findings.length).toBe(page < 11 ? PAGE : 20);
      seen.push(...result.findings);
    }
    expect(new Set(seen.map((finding) => finding.id)).size).toBe(520);
    const ranks = seen.map((finding) => SEVERITIES.indexOf(finding.severity));
    expect(ranks).toEqual([...ranks].sort((a, b) => a - b));
    expect(fetchFindings).toHaveBeenCalledTimes(4);
  });

  it('orders by the time to the microsecond, as the Sites do', async () => {
    const at = (id: string, lastSeen: string) => ({ id, severity: 'high', lastSeen }) as Finding;
    const result = await loadFindingsPage(
      [site('a'), site('b')],
      1,
      new Map(),
      server({
        a: [at('1', '2026-11-10T10:00:00.5Z'), at('2', '2026-11-10T10:00:00Z')],
        b: [at('3', '2026-11-10T10:00:00.500001Z')],
      }),
    );
    expect(result.findings.map((finding) => finding.id)).toEqual(['3', '1', '2']);
  });

  it('reports a Site that fails, tries it again, and limits how far a merged list goes', async () => {
    const lists: Record<string, Finding[]> = { a: fakeSite('a', 6000) };
    const cache: FindingsCache = new Map();
    const failed = await loadFindingsPage([site('a'), site('b')], 1, cache, server(lists));
    expect(failed.outcomes[1].error).toBe('unavailable');
    expect(failed.findings).toHaveLength(PAGE);
    expect([failed.total, failed.reachable]).toEqual([6000, MAX_MERGED]);
    lists.b = fakeSite('b', 10);
    const again = await loadFindingsPage([site('a'), site('b')], 1, cache, server(lists));
    expect(again.outcomes[1].error).toBeUndefined();
    expect(again.total).toBe(6010);
  });
});

describe('isNotRead', () => {
  it('marks open findings last seen over 30 days ago', () => {
    const now = new Date('2026-12-30T10:00:00Z');
    expect(isNotRead({ status: 'open', lastSeen: '2026-11-25T10:00:00Z' }, now)).toBe(true);
    expect(isNotRead({ status: 'open', lastSeen: '2026-12-10T10:00:00Z' }, now)).toBe(false);
    expect(isNotRead({ status: 'resolved', lastSeen: '2026-11-25T10:00:00Z' }, now)).toBe(false);
  });
});
