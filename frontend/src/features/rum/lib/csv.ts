import type { RumErrorsResponse, RumPagesResponse, RumRange } from '../../../entity/rum';
import { PARTIAL_ERRORS, PARTIAL_PAGES } from './partial';

type Row = (string | number | null)[];

/** Last, so the header stays the first row. */
const partialRow = (partial: boolean | undefined, why: string): Row[] =>
  partial ? [[`Partial data: ${why}`]] : [];

/** Rows for toCSV, which keeps visitors' text from running as a formula; null when unavailable. */
export const pagesCsv = ({ pages, other, partial }: RumPagesResponse): Row[] | null =>
  pages && [
    ['Page', 'Views', 'LCP ms', 'INP ms', 'CLS', 'TTFB ms', 'Error sessions'],
    ...[...pages, ...(other ? [{ ...other, page: 'Other pages' }] : [])].map((row) => [
      row.page,
      row.views,
      row.lcp,
      row.inp,
      row.cls,
      row.ttfb,
      row.errorSessions,
    ]),
    ...partialRow(partial, PARTIAL_PAGES),
  ];

export const errorsCsv = ({ errors, partial }: RumErrorsResponse): Row[] | null =>
  errors && [
    ['Name', 'Message', 'Page', 'Times', 'Sessions', 'First seen'],
    ...errors.map((row) => [
      row.name,
      row.message,
      row.page,
      row.count,
      row.sessions,
      row.firstSeen,
    ]),
    ...partialRow(partial, PARTIAL_ERRORS),
  ];

export const csvName = (kind: string, app: string, range: RumRange): string =>
  `rum-${kind}-${app.replace(/[^A-Za-z0-9._-]+/g, '-')}-${range}.csv`;
