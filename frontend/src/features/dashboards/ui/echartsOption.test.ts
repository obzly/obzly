import { describe, expect, it } from 'vitest';

import type { AggregationBucket, Panel } from '../../../entity/dashboards';
import { buildEchartsOption } from './echartsOption';

const palette = {
  text: '#111',
  muted: '#666',
  border: '#ccc',
  track: '#eee',
  panel: '#fff',
  series: ['#009966', '#3366cc'],
};

const panel = (type: Panel['type']): Panel => ({
  id: 'p1',
  title: 'Requests',
  type,
  source: 'logs',
  groupField: 'service',
  gridPos: { x: 0, y: 0, w: 6, h: 8 },
});

const grouped = (series: number, points: number): AggregationBucket[] => {
  const buckets: AggregationBucket[] = [];
  for (let t = 0; t < points; t++) {
    for (let s = 0; s < series; s++) {
      buckets.push({
        timestamp: new Date(1_700_000_000_000 + t * 60_000).toISOString(),
        // Every third series has no key: it draws as "(none)".
        groupKey: s % 3 === 2 ? '' : `service-${s}`,
        value: t * series + s,
      });
    }
  }
  return buckets;
};

describe('buildEchartsOption', () => {
  it('draws one series per group in first-seen order with its points in answer order', () => {
    const buckets = grouped(5, 4);
    const option = buildEchartsOption(panel('line'), { buckets }, palette);
    const series = option.series as { name: string; data: unknown[] }[];
    const keys = [...new Set(buckets.map((b) => b.groupKey || ''))];
    expect(series.map((s) => s.name)).toEqual(keys.map((k) => k || '(none)'));
    for (const [i, key] of keys.entries()) {
      expect(series[i].data).toEqual(
        buckets.filter((b) => (b.groupKey || '') === key).map((b) => [b.timestamp, b.value]),
      );
    }
  });

  it('reads each bucket once, not once per series', () => {
    let reads = 0;
    const buckets = grouped(60, 50).map(
      (bucket) =>
        new Proxy(bucket, {
          get(target, property, receiver) {
            if (property === 'groupKey') reads++;
            return Reflect.get(target, property, receiver);
          },
        }),
    );
    buildEchartsOption(panel('stackedBar'), { buckets }, palette);
    // The has-groups check stops at the first grouped bucket; grouping reads each once.
    expect(reads).toBeLessThanOrEqual(buckets.length + 1);
  });
});
