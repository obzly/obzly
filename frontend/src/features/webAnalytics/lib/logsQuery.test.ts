import { describe, expect, it } from 'vitest';

import {
  type LogsPanel,
  type LogsReport,
  type LogsTarget,
  logsPresetFor,
  logsSearchFor,
  quoteValue,
} from './logsQuery';
import { and, or, searchSize, searchText } from './searchNode';

// The reports come from logs the backend's logs_clicks_test.go stored, and that test runs these
// very searches over them and compares the counts. See there for how to write the file again.
interface Scenario {
  name: string;
  host: string;
  report: LogsReport & { requests: number; failed: number };
  clicks: { name: string; hits: number; query: string; notes: string[] }[];
}

const PANELS: LogsPanel[] = [
  'pages',
  'notFound',
  'static',
  'status',
  'referrers',
  'ips',
  'browsers',
  'crawlers',
  'vhosts',
  'methods',
  'protocols',
  'tls',
];

const clicksOf = ({ report, host }: Scenario): Scenario['clicks'] => {
  const targets: [string, number, LogsTarget][] = [
    ['all', report.requests, { kind: 'all' }],
    ['failed', report.failed, { kind: 'failed' }],
    ...PANELS.flatMap((panel) =>
      (report.panels[panel] ?? []).map((row): [string, number, LogsTarget] => [
        `${panel} ${row.key}`,
        row.hits,
        { kind: 'row', panel, key: row.key },
      ]),
    ),
  ];
  return targets.map(([name, hits, target]) => {
    const search = logsSearchFor(target, report, host);
    return { name, hits, query: search?.query ?? '', notes: search?.notes ?? [] };
  });
};

describe('logsSearchFor', () => {
  it('opens the searches the backend test proves', async () => {
    const { process } = globalThis as unknown as {
      process: { cwd: () => string; env: Record<string, string | undefined> };
    };
    const fsModule: string = 'node:fs';
    const fs = await import(/* @vite-ignore */ fsModule);
    const path = `${process.cwd()}/../backend/internal/features/webanalytics/testdata/logs_clicks.json`;
    const scenarios: Scenario[] = JSON.parse(fs.readFileSync(path, 'utf8'));
    if (process.env.UPDATE_LOGS_CLICKS) {
      const lines = (items: unknown[]) => items.map((item) => JSON.stringify(item)).join(',\n');
      const updated = scenarios.map((scenario) => {
        const clicks = clicksOf(scenario);
        const rest = JSON.stringify({ ...scenario, clicks: undefined });
        return `${rest.slice(0, -1)},"clicks":[\n${lines(clicks)}\n]}`;
      });
      fs.writeFileSync(path, `[\n${updated.join(',\n')}\n]\n`);
      return;
    }
    expect(scenarios.length).toBeGreaterThan(10);
    for (const scenario of scenarios)
      expect(clicksOf(scenario), scenario.name).toEqual(scenario.clicks);
  });
});

describe('quoteValue', () => {
  it('quotes operators and escapes quotes', () => {
    expect(quoteValue('a"b')).toBe('"a\\"b"');
    expect(quoteValue('plain')).toBe('plain');
  });
});

describe('searchText', () => {
  it('splits a group of more than 20 and counts what that adds', () => {
    const names = Array.from({ length: 21 }, (_, i) => `a=${i}`);
    expect(searchSize(or(...names))).toBe(23);
    expect(searchText(and('b=1', or('a=1', 'a=2'))!)).toBe('b=1 AND (a=1 OR a=2)');
  });
});

describe('logsPresetFor', () => {
  it('picks the nearest Logs preset, capped at 72 h', () => {
    expect(logsPresetFor(15 * 60_000)).toBe('15m');
    expect(logsPresetFor(86_400_000)).toBe('24h');
    expect(logsPresetFor(7 * 86_400_000)).toBe('72h');
  });
});
