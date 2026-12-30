import { describe, expect, it } from 'vitest';

import type { SiteAsset } from '../../../entity/inventory';
import {
  assetTableScroll,
  buildTree,
  describeChange,
  iconFor,
  logsSearchFor,
  since,
} from './assets';
import { chartQueries } from './charts';

const asset = (overrides: Partial<SiteAsset>): SiteAsset => ({
  id: overrides.key ?? 'id',
  projectId: 'p1',
  projectName: 'shop',
  kind: 'pod',
  key: 'k',
  name: 'n',
  subtype: '',
  parentKey: '',
  nodeKey: '',
  cluster: 'prd',
  namespace: 'shop',
  node: '',
  attributes: {},
  sources: ['metrics'],
  firstSeen: '2026-10-25T10:00:00Z',
  lastSeen: '2026-10-25T12:00:00Z',
  state: 'active',
  health: 'healthy',
  reasons: [],
  metrics: {},
  updatedAt: '2026-10-25T12:00:00Z',
  siteId: 's1',
  siteName: 'Site one',
  ...overrides,
});

describe('buildTree', () => {
  it('nests assets under their parents within one Site and project', () => {
    const tree = buildTree([
      asset({ kind: 'cluster', key: 'cluster:prd' }),
      asset({ kind: 'namespace', key: 'ns:prd/shop', parentKey: 'cluster:prd' }),
      asset({ kind: 'pod', key: 'pod:1', parentKey: 'ns:prd/shop' }),
      // Same keys on another Site stay apart.
      asset({ kind: 'pod', key: 'pod:2', parentKey: 'ns:prd/shop', siteId: 's2' }),
    ]);

    expect(tree.map((node) => node.key)).toEqual(['cluster:prd', 'pod:2']);
    expect(tree[0].children?.[0].key).toBe('ns:prd/shop');
    expect(tree[0].children?.[0].children?.[0].key).toBe('pod:1');
  });
});

describe('iconFor', () => {
  it('uses the cloud icon when the platform says so, else the Kubernetes one', () => {
    expect(iconFor(asset({ kind: 'cluster', attributes: { cloud_platform: 'aws_eks' } }))).toBe(
      '/icons/infra/aws-eks.svg',
    );
    expect(iconFor(asset({ kind: 'cluster' }))).toBe('/icons/infra/k8s-cluster.svg');
    expect(iconFor(asset({ kind: 'host', attributes: { cloud_platform: 'azure_vm' } }))).toBe(
      '/icons/infra/azure-vm.svg',
    );
    expect(iconFor(asset({ kind: 'host' }))).toBeUndefined();
    expect(iconFor(asset({ kind: 'workload', subtype: 'StatefulSet' }))).toBe(
      '/icons/infra/k8s-statefulset.svg',
    );
  });
});

describe('logsSearchFor', () => {
  it('scopes a pod by namespace and name, quoting what needs it', () => {
    expect(logsSearchFor(asset({ kind: 'pod', name: 'web-1' }))).toBe(
      'k8s_namespace_name=shop AND k8s_pod_name=web-1',
    );
    expect(logsSearchFor(asset({ kind: 'service', name: 'check out' }))).toBe(
      'service_name="check out"',
    );
  });
});

describe('describeChange', () => {
  it('says why an asset left', () => {
    const change = { change: 'state' as const, from: 'active', to: 'terminated' };
    expect(describeChange({ ...change, detail: 'Terminated in AWS' })).toBe(
      'Active → Terminated: Terminated in AWS',
    );
    expect(describeChange({ ...change, detail: '' })).toBe('Active → Terminated');
    expect(
      describeChange({ change: 'health', from: 'healthy', to: 'critical', detail: 'CPU at 99%' }),
    ).toBe('Critical: CPU at 99%');
  });
});

describe('hosts that share a name', () => {
  const host = (attributes: Record<string, string>) =>
    asset({ kind: 'host', node: 'web', name: 'web', attributes });

  it('are told apart by their id in charts and logs, others go by name alone', () => {
    const shared = host({ host_id: 'i-0a', host_name_shared: 'true' });
    for (const chart of chartQueries(shared)) {
      expect(chart.lines[0].query).toContain('host_id="i-0a"');
    }
    expect(logsSearchFor(shared)).toBe('host_name=web AND host_id=i-0a');
    const [cpu] = chartQueries(host({ host_id: 'i-0a' }));
    expect(cpu.lines[0].query).not.toContain('host_id');
    expect(logsSearchFor(host({ host_id: 'i-0a' }))).toBe('host_name=web');
  });
});

describe('chartQueries', () => {
  it("quotes label values so a name can't break the query", () => {
    const [cpu] = chartQueries(asset({ kind: 'pod', name: 'web"1' }));
    expect(cpu.lines[0].query).toContain('k8s_pod_name="web\\"1"');
  });

  it("matches a workload's pods by name prefix, regex-escaped", () => {
    const [cpu] = chartQueries(asset({ kind: 'workload', subtype: 'Deployment', name: 'a.b' }));
    expect(cpu.lines[0].query).toContain('k8s_pod_name=~"a\\\\.b-.+"');
  });
});

describe('since', () => {
  it('reads minutes, hours and days', () => {
    const now = Date.parse('2026-10-25T12:00:00Z');
    expect(since('2026-10-25T11:48:00Z', now)).toBe('12 min');
    expect(since('2026-10-25T09:00:00Z', now)).toBe('3 h');
    expect(since('2026-10-15T12:00:00Z', now)).toBe('10 d');
  });
});

describe('assetTableScroll', () => {
  it('draws only the visible rows of the tree, in a box that fits the window', () => {
    expect(assetTableScroll('tree', 1000)).toEqual({ virtual: true, scroll: { x: 1640, y: 680 } });
    // A short window still shows a useful number of rows.
    expect(assetTableScroll('tree', 500).scroll.y).toBe(360);
  });

  it('leaves the paged flat layout as it was', () => {
    expect(assetTableScroll('flat', 1000)).toEqual({ virtual: false, scroll: { x: 1640 } });
  });
});

describe('clusters that share a name', () => {
  it("shows no agent charts or logs of another account's cluster", () => {
    const theirs = asset({
      kind: 'cluster',
      key: 'cluster:cloud/210987654321/us-east-1/prd',
      name: 'prd',
      sources: ['cloud'],
    });
    expect(chartQueries(theirs)).toEqual([]);
    expect(logsSearchFor(theirs)).toBeUndefined();
    const ours = { ...theirs, key: 'cluster:prd' };
    expect(chartQueries(ours)).not.toEqual([]);
    expect(logsSearchFor(ours)).toBe('k8s_cluster_name=prd');
  });
});
