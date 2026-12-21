import { renderToString } from 'react-dom/server';
import { describe, expect, it, vi } from 'vitest';

import type { Span } from '../../../entity/traces';
import { VIRTUALIZE_AFTER_ROWS } from '../lib/waterfall';
import { TraceWaterfallComponent } from './TraceWaterfallComponent';

// The theme provider isn't needed to count rows.
vi.mock('./traceColors', () => ({
  useServiceColor: () => () => '#009966',
  formatDurationMs: (ms: number) => `${ms}ms`,
}));

const trace = (count: number): Span[] =>
  Array.from({ length: count }, (_, i) => ({
    id: `s${i}`,
    traceId: 't1',
    spanId: `s${i}`,
    parentSpanId: i === 0 ? undefined : 's0',
    name: `op ${i}`,
    serviceName: 'checkout',
    kind: 'INTERNAL',
    startTime: new Date(1_700_000_000_000 + i).toISOString(),
    endTime: new Date(1_700_000_000_000 + i + 5).toISOString(),
    durationMs: 5,
    statusCode: 'OK',
  }));

const renderedRows = (html: string) => html.split('aria-expanded=').length - 1;

describe('TraceWaterfallComponent', () => {
  it('draws only about a screenful of a 10,000-span trace', () => {
    const rows = renderedRows(renderToString(<TraceWaterfallComponent spans={trace(10_000)} />));
    expect(rows).toBeGreaterThan(10);
    expect(rows).toBeLessThan(60);
  });

  it('draws every row of a short trace', () => {
    const html = renderToString(<TraceWaterfallComponent spans={trace(VIRTUALIZE_AFTER_ROWS)} />);
    expect(renderedRows(html)).toBe(VIRTUALIZE_AFTER_ROWS);
  });
});
