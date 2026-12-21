import type { Span } from '../../../entity/traces';

export interface WaterfallRow {
  span: Span;
  depth: number;
  /** Bar position and width, in percent of the trace's duration. */
  leftPct: number;
  widthPct: number;
}

// A trace this long scrolls inside its own box and draws only the rows in view:
// 10,000 spans drawn at once froze the page for seconds. Shorter ones draw every row,
// so the browser's find-in-page still sees them all.
export const VIRTUALIZE_AFTER_ROWS = 200;

/** The spans in tree order (each parent before its children, siblings by start time), with their bars. */
export function buildWaterfallRows(spans: Span[]): WaterfallRow[] {
  if (spans.length === 0) return [];

  // Parsed once: sorting and the bars would otherwise parse each date many times.
  const startMs = new Map<Span, number>();
  let traceStart = Number.POSITIVE_INFINITY;
  let traceEnd = Number.NEGATIVE_INFINITY;
  for (const span of spans) {
    const start = new Date(span.startTime).getTime();
    const end = new Date(span.endTime).getTime();
    startMs.set(span, start);
    if (start < traceStart) traceStart = start;
    if (end > traceEnd) traceEnd = end;
  }
  const totalMs = Math.max(traceEnd - traceStart, 1);

  const spanIds = new Set(spans.map((s) => s.spanId));
  const childrenByParent = new Map<string, Span[]>();
  const roots: Span[] = [];
  for (const span of spans) {
    if (span.parentSpanId && spanIds.has(span.parentSpanId)) {
      const siblings = childrenByParent.get(span.parentSpanId);
      if (siblings) siblings.push(span);
      else childrenByParent.set(span.parentSpanId, [span]);
    } else {
      roots.push(span);
    }
  }

  const byStart = (a: Span, b: Span) => (startMs.get(a) ?? 0) - (startMs.get(b) ?? 0);
  roots.sort(byStart);
  for (const siblings of childrenByParent.values()) siblings.sort(byStart);

  const rows: WaterfallRow[] = [];
  // Iterative: a 10,000-span chain would overflow the stack as recursion. A span is drawn
  // once even if a repeated span id makes it its own ancestor.
  const drawn = new Set<Span>();
  const stack: { span: Span; depth: number }[] = [];
  for (let i = roots.length - 1; i >= 0; i--) stack.push({ span: roots[i], depth: 0 });
  while (stack.length > 0) {
    const { span, depth } = stack.pop()!;
    if (drawn.has(span)) continue;
    drawn.add(span);
    rows.push({
      span,
      depth,
      leftPct: (((startMs.get(span) ?? traceStart) - traceStart) / totalMs) * 100,
      widthPct: Math.max((span.durationMs / totalMs) * 100, 0.5),
    });
    const children = childrenByParent.get(span.spanId) ?? [];
    for (let i = children.length - 1; i >= 0; i--) {
      stack.push({ span: children[i], depth: depth + 1 });
    }
  }
  return rows;
}
