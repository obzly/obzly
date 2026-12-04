import { describe, expect, it } from 'vitest';

import type { RefusedSample, RefusedSource } from '../../../../entity/projects';
import { logsAroundLink, logsAroundSearch, sampleMessage, sourcesSummary } from './refusalDetail';

const source = (overrides: Partial<RefusedSource> = {}): RefusedSource => ({
  id: 's1',
  name: 'checkout',
  identifiedBy: 'k8s_workload',
  location: {
    cluster: 'contoso-prod',
    namespace: 'shop',
    workloadKind: 'deployment',
    workload: 'checkout',
  },
  count: 12,
  lastAt: '2026-12-04T05:00:00Z',
  ...overrides,
});

const sample = (overrides: Partial<RefusedSample> = {}): RefusedSample => ({
  receivedAt: '2026-12-04T05:00:01Z',
  timestamp: '2026-12-04T05:00:00Z',
  blank: 'empty',
  messageBytes: 0,
  fields: {
    k8s_namespace_name: 'shop',
    k8s_pod_name: 'checkout-7d9f-abcde',
    k8s_container_name: 'app',
  },
  ...overrides,
});

describe('logsAroundSearch', () => {
  it('searches the pod and container when the record has them', () => {
    expect(logsAroundSearch(sample(), source())).toBe(
      'k8s_namespace_name=shop k8s_pod_name=checkout-7d9f-abcde k8s_container_name=app',
    );
  });

  it('falls back to the service and host, then the workload', () => {
    expect(
      logsAroundSearch(
        sample({ fields: { service_name: 'pgs api', host_name: 'app-01' } }),
        source({ location: {} }),
      ),
    ).toBe('service_name="pgs api" host_name=app-01');
    expect(logsAroundSearch(sample({ fields: {} }), source())).toBe(
      'k8s_namespace_name=shop k8s_deployment_name=checkout',
    );
    expect(logsAroundSearch(sample({ fields: {} }), source({ location: {} }))).toBe('');
  });
});

describe('logsAroundLink', () => {
  it('opens Logs on the source a minute either side of the record', () => {
    const link = new URL(
      logsAroundLink(sample(), source(), 'p1', 'use1')!,
      'https://obzly.example.com',
    );
    expect(link.searchParams.get('site')).toBe('use1');
    expect(link.searchParams.get('project')).toBe('p1');
    expect(link.searchParams.get('tab')).toBe('search');
    expect(link.searchParams.get('from')).toBe('2026-12-04T04:59:00.000Z');
    expect(link.searchParams.get('to')).toBe('2026-12-04T05:01:00.000Z');
  });

  it('uses the arrival time when the record has no usable timestamp, and nothing when unplaced', () => {
    const link = new URL(
      logsAroundLink(sample({ timestamp: 'yesterday' }), source(), 'p1')!,
      'https://obzly.example.com',
    );
    expect(link.searchParams.get('from')).toBe('2026-12-04T04:59:01.000Z');
    expect(link.searchParams.has('site')).toBe(false);
    expect(logsAroundLink(sample({ fields: {} }), source({ location: {} }), 'p1')).toBeUndefined();
  });
});

describe('sourcesSummary and sampleMessage', () => {
  it('names the first sources and counts the rest', () => {
    const sources = [
      source(),
      source({ name: 'payments' }),
      source({ name: 'search' }),
      source({ name: 'cart' }),
    ];
    expect(sourcesSummary(sources)).toBe('from checkout, payments and 2 more');
    expect(sourcesSummary([source()])).toBe('from checkout');
    expect(sourcesSummary(undefined)).toBe('');
  });

  it('says what a blank message was made of', () => {
    expect(sampleMessage(sample({ blank: '3 spaces' }))).toBe('(blank: 3 spaces)');
    expect(sampleMessage(sample({ blank: undefined, message: 'hello' }))).toBe('hello');
  });
});
