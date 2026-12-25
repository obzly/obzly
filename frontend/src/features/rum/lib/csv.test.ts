import { describe, expect, it } from 'vitest';

import { toCSV } from '../../../shared/lib/csv';
import { csvName, errorsCsv, pagesCsv } from './csv';

describe('RUM CSV export', () => {
  it('keeps a formula a visitor sent from running, and unknown values empty', () => {
    const rows = errorsCsv({
      errors: [
        {
          group: 'g',
          name: '=HYPERLINK("https://example.net")',
          message: '@SUM(A1)',
          page: '/cart',
          count: 2,
          sessions: 1,
          firstSeen: null,
          isNew: false,
        },
      ],
    });
    expect(toCSV(rows ?? [])).toContain(
      `"'=HYPERLINK(""https://example.net"")","'@SUM(A1)","/cart","2","1",""`,
    );
  });

  it('adds the rest as one row, and has nothing for an unavailable list', () => {
    const row = { page: '/', views: 1, lcp: null, inp: 1, cls: 0, ttfb: 2, errorSessions: 0 };
    expect(pagesCsv({ pages: [row], other: { ...row, page: '' } })?.map((r) => r[0])).toEqual([
      'Page',
      '/',
      'Other pages',
    ]);
    expect(pagesCsv({ pages: null, other: null })).toBeNull();
  });

  it('says in its last row that the data is partial, and only then', () => {
    const page = { page: '/', views: 1, lcp: null, inp: 1, cls: 0, ttfb: 2, errorSessions: 0 };
    const pages = { pages: [page], other: null };
    expect(pagesCsv({ ...pages, partial: true })?.slice(-1)[0][0]).toMatch(
      /^Partial data: .*storage limit/,
    );
    expect(pagesCsv({ ...pages, partial: false })).toHaveLength(2);
    expect(errorsCsv({ errors: [], partial: true })?.slice(-1)[0][0]).toMatch(
      /^Partial data: .*storage limit/,
    );
    expect(errorsCsv({ errors: [], partial: false })).toHaveLength(1);
  });

  it('makes a safe file name', () => {
    expect(csvName('pages', 'Contoso / Shop', '24h')).toBe('rum-pages-Contoso-Shop-24h.csv');
  });
});
