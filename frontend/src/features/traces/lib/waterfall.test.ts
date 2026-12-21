import { describe, expect, it } from 'vitest';

import type { Span } from '../../../entity/traces';
import { buildWaterfallRows } from './waterfall';

const span = (
  spanId: string,
  parentSpanId: string | undefined,
  startMs: number,
  durationMs: number,
): Span => ({
  id: spanId,
  traceId: 't1',
  spanId,
  parentSpanId,
  name: `op-${spanId}`,
  serviceName: 'checkout',
  kind: 'SERVER',
  startTime: new Date(startMs).toISOString(),
  endTime: new Date(startMs + durationMs).toISOString(),
  durationMs,
  statusCode: 'OK',
});

describe('buildWaterfallRows', () => {
  it('orders parents before children and siblings by start time, with bars in percent', () => {
    const rows = buildWaterfallRows([
      span('c2', 'root', 600, 100),
      span('root', undefined, 0, 1000),
      span('c1', 'root', 100, 200),
      span('g1', 'c1', 150, 50),
      // Its parent isn't in the trace: drawn as a root.
      span('orphan', 'missing', 900, 100),
    ]);
    expect(rows.map((r) => [r.span.spanId, r.depth])).toEqual([
      ['root', 0],
      ['c1', 1],
      ['g1', 2],
      ['c2', 1],
      ['orphan', 0],
    ]);
    expect(rows[1].leftPct).toBeCloseTo(10);
    expect(rows[1].widthPct).toBeCloseTo(20);
    // Tiny spans keep a visible bar.
    expect(
      buildWaterfallRows([span('a', undefined, 0, 1000), span('b', 'a', 0, 0)])[1].widthPct,
    ).toBe(0.5);
  });

  it('handles a 10,000-span chain without overflowing the stack', () => {
    const spans = Array.from({ length: 10_000 }, (_, i) =>
      span(`s${i}`, i === 0 ? undefined : `s${i - 1}`, i, 10_000 - i),
    );
    const rows = buildWaterfallRows(spans);
    expect(rows).toHaveLength(10_000);
    expect(rows[9_999].depth).toBe(9_999);
  });

  it('stops on a span that is its own ancestor through a repeated id', () => {
    const rows = buildWaterfallRows([span('a', undefined, 0, 10), span('a', 'a', 1, 5)]);
    expect(rows).toHaveLength(2);
  });
});
