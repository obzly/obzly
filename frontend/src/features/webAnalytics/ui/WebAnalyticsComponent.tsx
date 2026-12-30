import {
  DownloadOutlined,
  LoadingOutlined,
  ReloadOutlined,
  SettingOutlined,
} from '@ant-design/icons';
import { Alert, App, Button, Dropdown, Segmented, Select, Spin, Switch, Tooltip } from 'antd';
import dayjs from 'dayjs';
import type { JSX } from 'react';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';

import { projectApi } from '../../../entity/projects';
import {
  type WebAnalyticsReport,
  type WebAnalyticsRow,
  type WebAnalyticsSource,
  type WebAnalyticsTotals,
  webAnalyticsApi,
} from '../../../entity/webAnalytics';
import { downloadText, toCSV, useVisibleInterval } from '../../../shared/lib';
import { absoluteChange, relativeChange } from '../../../shared/lib/periodChange';
import { useTheme } from '../../../shared/theme';
import { useDisplayTimezone } from '../../../shared/time';
import { Card, KpiTile } from '../../../shared/ui/v2';
import type { TimeRange } from '../../query/ui/TimeRangePickerComponent';
import {
  RANGE_PRESETS,
  type RangePreset,
  clockTime,
  comparisonNote,
  countryName,
  dateTime,
  formatBytes,
  formatCount,
  formatMs,
  formatShare,
  rangeStart,
  timeSpan,
} from '../lib/format';
import { type LogsPanel, type LogsTarget, logsSearchFor } from '../lib/logsQuery';
import { areAccessLogsSampled } from '../lib/sampledAccessLogs';
import { SourcePicker } from './SourcePicker';
import { WebAnalyticsSettingsDrawer } from './WebAnalyticsSettingsDrawer';
import { HeatmapPanel, RequestsChart, StatusPanel } from './charts';
import { ListPanel, type PanelColumn, type TagTone } from './panels';

interface Props {
  projectId: string;
  /** Back to Search on these clauses over range (the Logs views contract). */
  onOpenLogs: (clauses: string[], range: TimeRange) => void;
}

// Auto refresh is off until the user turns it on: each refresh rebuilds the
// live part of the report from raw logs, which is heavy on a large site.
const REFRESH_OPTIONS = [
  { value: 30_000, label: '30 s' },
  { value: 60_000, label: '1 min' },
  { value: 300_000, label: '5 min' },
  { value: 900_000, label: '15 min' },
];
const DEFAULT_REFRESH_MS = 60_000;
const DB_IP_URL = 'https://db-ip.com';

// A project can have dozens of sources; listing them all buries the message.
const names = (sources: WebAnalyticsSource[]) =>
  sources.length <= 2 ? sources.map((s) => s.name).join(' and ') : `${sources.length} sources`;

const hitsColumn: PanelColumn = {
  label: 'Hits',
  value: (r) => formatCount(r.hits),
  csv: (r) => r.hits,
};
const visitorsColumn: PanelColumn = {
  label: 'Visitors',
  value: (r) => (r.visitors === undefined ? 'n/a' : formatCount(r.visitors)),
  csv: (r) => r.visitors ?? '',
};
const bandwidthColumnOf = (known: boolean): PanelColumn => ({
  label: 'Bandwidth',
  value: (r) => (known ? formatBytes(r.bytes) : 'n/a'),
  csv: (r) => (known ? r.bytes : ''),
});

const shareColumn = (
  rows: WebAnalyticsRow[],
  of: (r: WebAnalyticsRow) => number = (r) => r.hits,
): PanelColumn => {
  const total = rows.reduce((sum, r) => sum + of(r), 0);
  return {
    label: 'Share',
    value: (r) => (total ? formatShare(of(r) / total) : 'n/a'),
    csv: (r) => (total ? (of(r) / total).toFixed(4) : ''),
  };
};

const ago = (iso: string | undefined, now: number): string => {
  if (!iso) return 'n/a';
  const minutes = Math.max(0, Math.round((now - new Date(iso).getTime()) / 60_000));
  if (minutes < 60) return `${minutes} min ago`;
  const hours = Math.round(minutes / 60);
  return hours < 48 ? `${hours} h ago` : `${Math.round(hours / 24)} d ago`;
};

/** A report with what was asked for, so another range's numbers never carry this one's name. */
interface LoadedReport {
  report: WebAnalyticsReport;
  range: RangePreset;
  sources: string[];
  host: string;
  at: number;
}

/** Prints in light colours; index.css leaves everything but the report out. */
const printReport = () => {
  const root = document.documentElement;
  if (root.classList.contains('dark')) {
    root.classList.remove('dark');
    window.addEventListener('afterprint', () => root.classList.add('dark'), { once: true });
  }
  window.print();
};

const rangeOf = (range: RangePreset) =>
  RANGE_PRESETS.find((p) => p.value === range) ?? RANGE_PRESETS[2];

/** Web analytics: GoAccess-style reports from the access logs the project's web servers send. */
export const WebAnalyticsComponent = ({ projectId, onOpenLogs }: Props): JSX.Element => {
  const { message } = App.useApp();
  const { chartColors, status, definition } = useTheme();
  const [timezone] = useDisplayTimezone();
  const [range, setRange] = useState<RangePreset>('24h');
  const [sources, setSources] = useState<string[]>([]);
  const [host, setHost] = useState('');
  const [live, setLive] = useState(false);
  const [refreshMs, setRefreshMs] = useState(DEFAULT_REFRESH_MS);
  const [loaded, setLoaded] = useState<LoadedReport | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [showHow, setShowHow] = useState(false);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [refreshToken, setRefreshToken] = useState(0);
  // Whether a log sampling rule may drop access logs.
  const [isSampled, setSampled] = useState(false);
  const abortRef = useRef<AbortController | null>(null);
  const loadingRef = useRef(false);

  const load = useCallback(() => {
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    setLoading(true);
    loadingRef.current = true;
    const now = new Date();
    webAnalyticsApi
      .report(
        projectId,
        { from: rangeStart(range, now).toISOString(), sources, host: host || undefined },
        controller.signal,
      )
      .then((next) => {
        setLoaded({ report: next, range, sources, host, at: Date.now() });
        setError(null);
      })
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        setError(e instanceof Error ? e.message : 'Failed to build the report');
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
          loadingRef.current = false;
        }
      });
  }, [projectId, range, sources, host]);

  useEffect(() => {
    load();
    return () => abortRef.current?.abort();
  }, [load, refreshToken]);

  useEffect(() => {
    setSampled(false);
    let isCurrent = true;
    projectApi
      .getRetentionPolicies(projectId)
      .then((policies) => {
        const rules = policies.find((p) => p.signal === 'logs')?.sampleRules ?? [];
        if (isCurrent) setSampled(areAccessLogsSampled(rules));
      })
      // Only a hint: the report shows without it.
      .catch(() => undefined);
    return () => {
      isCurrent = false;
    };
  }, [projectId]);

  // A tick while a report is still building would abort and restart it, so a
  // report slower than the interval would never finish: skip that tick.
  useVisibleInterval(
    () => {
      if (!loadingRef.current) setRefreshToken((t) => t + 1);
    },
    refreshMs,
    live,
  );
  const refreshLabel = REFRESH_OPTIONS.find((o) => o.value === refreshMs)?.label ?? '';

  const report = loaded?.report ?? null;
  const chosenRange = rangeOf(range);
  const rangeInfo = rangeOf(loaded?.range ?? range);
  // Another range, sources or host than the ones asked for.
  const outdated =
    loaded !== null &&
    (loaded.range !== range || loaded.sources !== sources || loaded.host !== host);
  const retry = () => setRefreshToken((t) => t + 1);
  const allSources = report?.sources ?? [];
  const selectedSources = useMemo(
    () => (report ? allSources.filter((s) => report.selected.includes(s.key)) : []),
    [report, allSources],
  );
  // Some sources can be left out of totals, so the default isn't always every one.
  const allSelected = selectedSources.length === allSources.length;
  /** Opens exactly the requests target counted; undefined when no search can find them. */
  const openLogs = (target: LogsTarget): (() => void) | undefined => {
    const search = loaded && logsSearchFor(target, loaded.report, loaded.host);
    if (!loaded || !search) return undefined;
    return () => {
      onOpenLogs([search.query], {
        from: dayjs(loaded.report.from),
        // Logs that came after the report aren't in its numbers.
        to: dayjs(loaded.report.live.to),
      });
      if (search.notes.length > 0) void message.info(search.notes.join(' '), 8);
    };
  };
  const openRow = (panel: LogsPanel) => (row: WebAnalyticsRow) =>
    openLogs({ kind: 'row', panel, key: row.key });

  const color = (i: number) => chartColors[i % chartColors.length];
  const trend = (values: number[]) =>
    values.length > 1 && values.some((v) => v > 0) ? values : undefined;

  const exportCsv = () => {
    if (!report) return;
    const sections: [string, WebAnalyticsRow[]][] = [
      ['Requested URLs', report.panels.pages],
      ['Not found (404)', report.panels.notFound],
      ['Crawlers', report.panels.crawlers ?? []],
      ['Status codes', report.panels.status],
      ['Referring sites', report.panels.referrers],
      ['Visitors by IP', report.panels.ips],
      ['Browsers', report.panels.browsers],
      ['Operating systems', report.panels.systems],
      ['Devices', report.panels.devices],
      ['Countries', report.panels.countries.map((r) => ({ ...r, key: countryName(r.key) }))],
      ['Static files', report.panels.static],
      ['Virtual hosts', report.panels.vhosts],
      ['Methods', report.panels.methods],
      ['Protocols', report.panels.protocols],
      ['TLS', report.panels.tls],
    ];
    const rows: (string | number)[][] = [
      ['Panel', 'Key', 'Hits', 'Visitors', 'Bandwidth (bytes)', '5xx', 'Country'],
    ];
    for (const [panel, list] of sections) {
      for (const r of list)
        rows.push([
          panel,
          r.key,
          r.hits,
          r.visitors ?? '',
          report.totals.bytesKnown === false ? '' : r.bytes,
          r.errors5xx,
          r.country ?? '',
        ]);
    }
    downloadText(`web-analytics-${rangeInfo.value}.csv`, toCSV(rows), 'text/csv');
  };

  const rangePicker = (
    <Segmented
      aria-label="Time range"
      value={range}
      onChange={(value) => setRange(value as RangePreset)}
      options={RANGE_PRESETS.map((p) => ({ value: p.value, label: p.label }))}
    />
  );
  const refreshButton = (
    <Tooltip title="Rebuild the report now">
      <Button icon={<ReloadOutlined />} aria-label="Refresh" disabled={loading} onClick={retry} />
    </Tooltip>
  );
  const settingsButton = (
    <Tooltip title="Web analytics settings (fields, privacy, bots, GeoIP)">
      <Button
        icon={<SettingOutlined />}
        aria-label="Web analytics settings"
        onClick={() => setSettingsOpen(true)}
      />
    </Tooltip>
  );
  const settingsDrawer = settingsOpen && (
    <WebAnalyticsSettingsDrawer
      projectId={projectId}
      onClose={() => setSettingsOpen(false)}
      onSaved={retry}
    />
  );

  if (!loaded || !report) {
    return (
      <div className="space-y-4">
        <div className="flex flex-wrap items-center gap-2.5">
          <h2 className="m-0 min-w-[280px] flex-1 text-[22px] font-semibold text-gray-900 dark:text-gray-50">
            Web analytics
          </h2>
          {rangePicker}
          {refreshButton}
          {settingsButton}
        </div>
        {error && !loading ? (
          <Alert
            type="error"
            showIcon
            title="Couldn’t build the report"
            description={error}
            action={
              <span className="flex flex-wrap gap-2">
                <Button size="small" onClick={retry}>
                  Try again
                </Button>
                {range !== '1h' && range !== '15m' && (
                  <Button size="small" onClick={() => setRange('1h')}>
                    Try the last hour
                  </Button>
                )}
              </span>
            }
          />
        ) : (
          <div className="flex flex-col items-center gap-3 py-24 text-center text-sm text-gray-500 dark:text-gray-400">
            <Spin indicator={<LoadingOutlined spin />} />
            <span>
              Building the report for the {chosenRange.text}. Hours that aren’t summarised yet are
              read from the raw logs, which can take a minute on a busy project.
            </span>
          </div>
        )}
        {settingsDrawer}
      </div>
    );
  }

  const { totals, panels } = report;
  // Changes compare whole hours only; a Site of an older release sends just the totals.
  const compared = comparisonNote(report.comparison, timezone);
  const current = report.comparison === undefined ? totals : report.comparison?.current;
  const previous = report.comparison === undefined ? report.previous : report.comparison?.previous;
  const series = report.series;
  const noDuration = selectedSources.filter((s) => !report.totals.durationSources.includes(s.key));
  const durationSources = selectedSources.filter((s) =>
    report.totals.durationSources.includes(s.key),
  );
  const noReferrer = selectedSources.filter(
    (s) => s.requests > 0 && (!s.hasReferrer || !s.hasUserAgent),
  );
  const noTls = selectedSources.filter((s) => s.requests > 0 && !s.hasTls);
  const selectedRequests = selectedSources.reduce((sum, s) => sum + s.requests, 0);
  const failedShareOf = (t: WebAnalyticsTotals | null | undefined) =>
    t?.requests ? (t.failed / t.requests) * 100 : null;
  const failedShare = failedShareOf(totals);
  const now = loaded.at;
  const bytesKnown = totals.bytesKnown !== false;
  const bandwidthColumn = bandwidthColumnOf(bytesKnown);
  const noBytes = selectedSources.filter((s) => s.requests > 0 && s.hasBytes === false);
  const short = !report.rollups.used;

  const rollupNote = short
    ? 'not used for ranges under 2 hours'
    : report.rollups.hours > 0 && report.rollups.from && report.rollups.to
      ? `${report.rollups.hours} closed hour${report.rollups.hours === 1 ? '' : 's'}, ` +
        timeSpan(report.rollups.from, report.rollups.to, timezone) +
        (report.rollups.lastBuiltAt
          ? `, built ${clockTime(report.rollups.lastBuiltAt, timezone)}`
          : '')
      : 'no closed hours summarised yet';
  const liveNote =
    `${short ? 'the whole range' : timeSpan(report.live.from, report.live.to, timezone)} read from raw logs ` +
    `(${formatCount(report.live.rows)} requests, ${(report.live.durationMs / 1000).toFixed(1)} s` +
    `${report.live.cached ? ', shared' : ''})` +
    (report.live.partial ? ', partial: some of it took too long to read and is left out' : '') +
    (live ? `, refreshing every ${refreshLabel}` : '');

  const kpis = (
    <section
      aria-label="Totals"
      className="grid grid-cols-1 gap-4 min-[1700px]:grid-cols-7 sm:grid-cols-2 lg:grid-cols-4"
    >
      <KpiTile
        label="Requests"
        value={formatCount(totals.requests)}
        change={relativeChange(current?.requests, previous?.requests, 'neither')}
        trend={trend(series.map((b) => b.requests))}
        color={color(0)}
        note={
          selectedSources.length > 1
            ? `From ${selectedSources.length} sources. A request logged by two of them counts twice.`
            : undefined
        }
        onClick={openLogs({ kind: 'all' })}
      />
      <KpiTile
        label="Page views"
        value={typeof totals.pageViews === 'number' ? formatCount(totals.pageViews) : 'n/a'}
        change={relativeChange(current?.pageViews, previous?.pageViews, 'up')}
        color={color(4)}
        note={
          typeof totals.pageViews === 'number'
            ? 'Pages opened, without static files, redirects and errors.'
            : 'Some hours of this range were summarised before page views were counted.'
        }
      />
      <KpiTile
        label="Unique visitors"
        value={totals.visitors === null ? 'n/a' : formatCount(totals.visitors)}
        change={relativeChange(current?.visitors, previous?.visitors, 'up')}
        trend={totals.visitors === null ? undefined : trend(series.map((b) => b.visitors))}
        color={color(1)}
        note={
          totals.visitors === null
            ? 'The selected sources log no client address.'
            : `Distinct IP + browser${report.excludeBots ? ', crawlers left out' : ''}.`
        }
      />
      <KpiTile
        label="Failed requests"
        value={failedShare === null ? 'n/a' : failedShare.toFixed(1)}
        unit={failedShare === null ? undefined : '%'}
        change={absoluteChange(
          failedShareOf(current),
          failedShareOf(previous),
          'down',
          (d) => `${d.toFixed(1)} pt`,
        )}
        trend={trend(
          series.map((b) => (b.requests ? ((b.status4xx + b.status5xx) / b.requests) * 100 : 0)),
        )}
        color={status.bad}
        onClick={openLogs({ kind: 'failed' })}
      />
      <KpiTile
        label="Not found (404)"
        value={formatCount(totals.notFound)}
        change={relativeChange(current?.notFound, previous?.notFound, 'down')}
        color={status.warn}
        onClick={openLogs({ kind: 'row', panel: 'status', key: '404' })}
      />
      <KpiTile
        label="Bandwidth"
        value={bytesKnown ? formatBytes(totals.bytes) : 'n/a'}
        change={
          bytesKnown
            ? relativeChange(current?.bytes, previous?.bytes, 'neither')
            : { text: 'not logged', tone: 'neutral' }
        }
        trend={trend(series.map((b) => b.bytes))}
        color={color(2)}
        note={
          !bytesKnown
            ? 'The selected sources log no response size.'
            : noBytes.length
              ? `Sum of response body bytes. ${names(noBytes)} ` +
                `${noBytes.length === 1 ? 'doesn’t' : 'don’t'} log them.`
              : 'Sum of response body bytes.'
        }
      />
      <KpiTile
        label="Response time p95"
        value={totals.p95Ms === null ? 'n/a' : formatMs(totals.p95Ms)}
        change={
          totals.p95Ms === null
            ? { text: 'not logged', tone: 'neutral' }
            : noDuration.length
              ? {
                  text: `${durationSources.length} of ${selectedSources.length} sources`,
                  tone: 'neutral',
                }
              : relativeChange(current?.p95Ms, previous?.p95Ms, 'down')
        }
        note={
          !noDuration.length
            ? `From ${names(durationSources)}.`
            : !durationSources.length
              ? 'No data to show. Nginx: add $request_length $request_time to the end of the log format. ' +
                'Apache: add %D. If a collector reads the log files, copy its new configuration from ' +
                'Data sources as well.'
              : `From ${names(durationSources)} only. ${names(noDuration)} ` +
                `${noDuration.length === 1 ? 'doesn’t' : 'don’t'} log response time.`
        }
      />
    </section>
  );

  const pathTag = (row: WebAnalyticsRow): { text: string; tone: TagTone } | undefined => {
    if (row.tag === 'scanner') return { text: 'scanner', tone: 'muted' };
    if (row.tag === 'broken link') return { text: 'broken link', tone: 'warn' };
    return undefined;
  };
  const geoOn = report.geo.enabled;
  const methodRows = [...panels.methods, ...panels.protocols];

  return (
    <div className="space-y-4" data-print-page>
      <div className="flex flex-wrap items-center gap-2.5">
        <div className="min-w-[280px] flex-1">
          <h2 className="m-0 text-[22px] font-semibold text-gray-900 dark:text-gray-50">
            Web analytics
          </h2>
          <p className="m-0 mt-0.5 text-sm text-gray-500 dark:text-gray-400">
            From the access logs your web servers send · {rangeInfo.text}, from{' '}
            {dateTime(report.from, timezone)}
            {loaded.host && ` · ${loaded.host}`}
            {loading && <LoadingOutlined spin className="ml-2" />}
          </p>
        </div>
        <div className="contents print:hidden">
          {rangePicker}
          <SourcePicker
            sources={allSources}
            selected={sources}
            onApply={(keys) => {
              setSources(keys);
              setHost('');
            }}
          />
          <Select
            aria-label="Host"
            className="min-w-[180px]"
            value={host}
            onChange={setHost}
            popupMatchSelectWidth={false}
            options={[
              { value: '', label: 'All hosts' },
              ...report.hosts.map((h) => ({
                value: h.host,
                label: (
                  <span className="flex justify-between gap-3">
                    <span>{h.host}</span>
                    <span className="text-xs text-gray-500 dark:text-gray-400">
                      {selectedRequests ? formatShare(h.requests / selectedRequests) : ''}
                    </span>
                  </span>
                ),
              })),
            ]}
          />
          {refreshButton}
          <Tooltip title="Rebuild the current hour on a timer. Each refresh reads the latest raw logs, so a longer interval is lighter on a busy site.">
            <span className="inline-flex items-center gap-2 rounded-[10px] border border-gray-200 px-3 py-1 text-sm text-gray-500 dark:border-gray-700 dark:text-gray-400">
              Auto refresh
              <Switch size="small" checked={live} onChange={setLive} aria-label="Auto refresh" />
              {live && (
                <Select
                  size="small"
                  variant="borderless"
                  aria-label="Refresh interval"
                  className="w-[84px]"
                  value={refreshMs}
                  onChange={setRefreshMs}
                  options={REFRESH_OPTIONS}
                />
              )}
            </span>
          </Tooltip>
          {settingsButton}
          <Dropdown
            trigger={['click']}
            menu={{
              items: [
                { key: 'csv', label: 'CSV (every panel)', onClick: exportCsv },
                { key: 'pdf', label: 'Print or save as PDF', onClick: printReport },
              ],
            }}
          >
            <Tooltip title="Export this report (CSV of every panel, or PDF)">
              <Button icon={<DownloadOutlined />} aria-label="Export report" />
            </Tooltip>
          </Dropdown>
        </div>
      </div>

      {!allSelected && selectedSources.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="text-xs text-gray-500 dark:text-gray-400">Report built from</span>
          {selectedSources.map((s) => (
            <span
              key={s.key}
              className="inline-flex items-center gap-1 rounded-lg border border-gray-200 bg-gray-50 px-2 py-0.5 font-mono text-[12.5px] dark:border-gray-700 dark:bg-gray-900/60"
            >
              {s.name}
              {selectedSources.length > 1 && (
                <button
                  type="button"
                  aria-label={`Remove ${s.name} from the report`}
                  className="cursor-pointer border-0 bg-transparent p-0 text-gray-500"
                  onClick={() =>
                    setSources(selectedSources.map((o) => o.key).filter((k) => k !== s.key))
                  }
                >
                  ×
                </button>
              )}
            </span>
          ))}
        </div>
      )}

      <div className="flex flex-wrap items-center gap-2.5 rounded-xl border border-gray-200 bg-white px-3.5 py-2.5 text-[13px] text-gray-800 dark:border-gray-700 dark:bg-gray-800 dark:text-gray-100">
        <span className="bg-accent-500/10 text-accent-700 dark:text-accent-400 rounded-full px-2.5 py-0.5 text-xs font-medium">
          Rollups
        </span>
        <span>{rollupNote}</span>
        <span className="text-gray-400">+</span>
        <span
          className={`inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 text-xs font-medium ${
            live
              ? 'bg-accent-500/10 text-accent-700 dark:text-accent-400'
              : 'bg-gray-100 text-gray-500 dark:bg-gray-700 dark:text-gray-300'
          }`}
        >
          <span className={`h-2 w-2 rounded-full ${live ? 'bg-accent-500' : 'bg-gray-400'}`} />
          {live ? `Auto refresh ${refreshLabel}` : 'Auto refresh off'}
        </span>
        <span>{liveNote}</span>
        <span className="flex-1" />
        <Button type="link" size="small" className="!px-0" onClick={() => setShowHow((v) => !v)}>
          {showHow ? 'Hide' : 'How is this built?'}
        </Button>
      </div>

      {showHow && (
        <Card className="!gap-2 bg-gray-50 dark:bg-gray-900/60">
          <strong className="font-semibold text-gray-900 dark:text-gray-50">
            How this report is built
          </strong>
          <p className="m-0 mt-1.5 text-[13px] text-gray-700 dark:text-gray-200">
            Each closed hour is summarised once, a few minutes after it ends, into small rollup
            tables (counts by status, path, referrer, browser, country…) kept per source and host.
            The hour in progress, and any hour not summarised yet, is read from the raw logs when
            you open the page or refresh it, and on the interval you choose with Auto refresh (off
            until you turn it on). A range merges the stored hours (whole days past a few days) with
            the live part, so 7 or 30 days load as fast as one hour. Ranges under 2 hours are read
            from raw logs. An hour that gets more logs later is summarised again.
          </p>
          <p className="m-0 mt-1.5 text-[13px] text-gray-500 dark:text-gray-400">
            Unique visitors can’t be added across hours, so each hour keeps a small mergeable sketch
            (HyperLogLog) instead of a count: any range counts a visitor once, within about 2%. Top
            lists keep each hour’s busiest 100 rows. Rollups follow the project’s log retention
            unless set shorter in settings. Hours are summarised while someone opens this page at
            least once in 30 days. Changes compare the whole hours of the range with the same hours
            of the period before (a day earlier for 24 hours, 7 days earlier for 7 days), without
            the hour in progress. An hour known only on one side is left out on both.
          </p>
        </Card>
      )}

      {error && (
        <Alert
          type="warning"
          showIcon
          title={
            loaded.range === range
              ? 'Couldn’t refresh the report'
              : `Couldn’t load the ${chosenRange.text}. This is still the ${rangeInfo.text}.`
          }
          description={error}
          action={
            <Button size="small" onClick={retry} disabled={loading}>
              Try again
            </Button>
          }
        />
      )}

      {report.rollups.missing > 0 && (
        <Alert
          type="info"
          showIcon
          title={`${report.rollups.missing} hour${report.rollups.missing === 1 ? '' : 's'} in this range ${
            report.rollups.missing === 1 ? 'isn’t' : 'aren’t'
          } summarised yet and ${report.rollups.missing === 1 ? 'is' : 'are'} left out.`}
          description={
            report.summaries?.enabled === false
              ? 'Hourly summaries are switched off in settings.'
              : 'The worker builds missing hours of the last 7 days, newest first, a few at a time.'
          }
        />
      )}

      {isSampled && allSources.length > 0 && (
        <Alert
          type="info"
          showIcon
          title="A log sampling rule may drop some access logs, so these numbers can be too low."
          description="Rules are in Project settings › Retention & sampling."
        />
      )}

      {noReferrer.length > 0 && (
        <div className="flex items-start gap-2.5 rounded-xl bg-orange-500/10 px-3.5 py-2.5 text-[13px] text-gray-800 dark:text-gray-100">
          <span className="font-bold text-orange-600 dark:text-orange-400">!</span>
          <span className="flex-1">
            <strong className="font-semibold">{names(noReferrer)}</strong>{' '}
            {noReferrer.length === 1 ? 'logs' : 'log'} no referrer or browser
            {noReferrer.length === 1 && noReferrer[0].format
              ? ` (${noReferrer[0].format} format)`
              : ''}
            . Referrers, browsers and operating systems leave out{' '}
            {selectedRequests
              ? formatShare(noReferrer.reduce((sum, s) => sum + s.requests, 0) / selectedRequests)
              : 'some'}{' '}
            of requests.{' '}
            <Button
              type="link"
              size="small"
              className="!h-auto !p-0"
              onClick={() => setSettingsOpen(true)}
            >
              Fix in field mapping
            </Button>
          </span>
        </div>
      )}

      {allSources.length === 0 ? (
        <Card>
          <strong className="font-semibold text-gray-900 dark:text-gray-50">
            No access logs yet
          </strong>
          <p className="m-0 mt-1.5 text-sm text-gray-500 dark:text-gray-400">
            Web analytics reads logs that carry access-log fields: a status code plus a method or
            path. Add a web server (Nginx, Apache, Envoy, Traefik, HAProxy, IIS) under Settings ›
            Data sources, or send logs with OpenTelemetry names such as http_response_status_code
            and url_path. Kubernetes ingress logs in the combined format are recognised as they are.
          </p>
        </Card>
      ) : (
        <div
          className={`space-y-4 transition-opacity ${outdated && loading ? 'pointer-events-none opacity-40' : ''}`}
          aria-busy={outdated && loading}
        >
          {kpis}
          {compared && (
            <p className="-mt-2 mb-4 text-xs text-gray-500 dark:text-gray-400">{compared}</p>
          )}

          <RequestsChart
            series={series}
            bucketSeconds={report.bucketSeconds}
            rangeText={rangeInfo.text}
            status={status}
            visitorsColor={color(1)}
            bandwidthColor={color(2)}
            textColor={definition.colors.text}
            visitorsKnown={totals.visitors !== null}
            bytesKnown={bytesKnown}
            timezone={timezone}
          />

          <div className="grid grid-cols-[repeat(auto-fit,minmax(380px,1fr))] gap-4">
            <ListPanel
              title="Requested URLs"
              subtitle="What visitors opened; static files, redirects and 404s left out"
              keyLabel="Path"
              rows={panels.pages}
              columns={[
                hitsColumn,
                visitorsColumn,
                bandwidthColumn,
                {
                  label: '5xx',
                  value: (r) => formatShare(r.hits ? r.errors5xx / r.hits : 0),
                  csv: (r) => r.errors5xx,
                  tone: (r) =>
                    r.hits && r.errors5xx / r.hits >= 0.01
                      ? 'text-red-600 dark:text-red-400'
                      : undefined,
                },
              ]}
              color={color(0)}
              mono
              note="IDs in paths are grouped (/catalog/:id), the same way Obzly groups log patterns."
              openRow={openRow('pages')}
              onOpenAll={openLogs({ kind: 'all' })}
              csvName="requested-urls"
            />
            <ListPanel
              title="Not found (404)"
              subtitle="Most are scanners; real broken links are tagged"
              keyLabel="Path"
              rows={panels.notFound}
              columns={[
                hitsColumn,
                visitorsColumn,
                {
                  label: 'Last seen',
                  value: (r) => ago(r.lastSeen, now),
                  csv: (r) => r.lastSeen ?? '',
                },
              ]}
              color={status.warn}
              mono
              tag={pathTag}
              openRow={openRow('notFound')}
              onOpenAll={openLogs({ kind: 'row', panel: 'status', key: '404' })}
              csvName="not-found"
            />
            <StatusPanel
              rows={panels.status}
              total={totals.requests}
              status={status}
              openStatus={(code) => openLogs({ kind: 'row', panel: 'status', key: code })}
              onOpenAll={openLogs({ kind: 'all' })}
            />
            <ListPanel
              title="Referring sites"
              subtitle="Where visitors came from; own hosts left out"
              keyLabel="Site"
              rows={panels.referrers}
              empty={
                noReferrer.length === selectedSources.length && noReferrer.length > 0
                  ? 'No data to show. The selected sources don’t log the referrer.'
                  : undefined
              }
              columns={[hitsColumn, visitorsColumn]}
              color={color(3)}
              tag={(r) => (r.tag === 'search' ? { text: 'search', tone: 'info' } : undefined)}
              note={
                noReferrer.length === selectedSources.length && noReferrer.length > 0
                  ? undefined
                  : noReferrer.length
                    ? `Leaves out ${names(noReferrer)} (no referrer in the log format).`
                    : undefined
              }
              openRow={openRow('referrers')}
              onOpenAll={openLogs({ kind: 'all' })}
              csvName="referring-sites"
            />
            <ListPanel
              title="Visitors by IP"
              subtitle={
                report.ipMode === 'full'
                  ? 'Full addresses are stored'
                  : report.ipMode === 'truncate'
                    ? 'Addresses truncated to /24 (IPv4) and /48 (IPv6)'
                    : 'Addresses hashed per project; the same visitor keeps the same hash'
              }
              keyLabel="Address"
              rows={panels.ips}
              columns={[
                hitsColumn,
                bandwidthColumn,
                ...(geoOn
                  ? [
                      {
                        label: 'Country',
                        value: (r: WebAnalyticsRow) => (r.country ? countryName(r.country) : 'n/a'),
                        csv: (r: WebAnalyticsRow) => r.country ?? '',
                      },
                    ]
                  : []),
              ]}
              color={color(4)}
              mono
              note={
                report.excludeBots
                  ? 'Known crawlers are left out (settings).'
                  : 'Crawlers are included.'
              }
              openRow={openRow('ips')}
              csvName="visitors-by-ip"
            />
            <ListPanel
              title="Browsers"
              subtitle="From the User-Agent header"
              keyLabel="Browser"
              rows={panels.browsers}
              columns={[visitorsColumn, shareColumn(panels.browsers, (r) => r.visitors ?? r.hits)]}
              color={color(0)}
              tag={(r) => (r.key === 'Crawlers' ? { text: 'bot', tone: 'muted' } : undefined)}
              note={
                noReferrer.length
                  ? `Leaves out ${names(noReferrer)} (no User-Agent in the log format).`
                  : undefined
              }
              openRow={openRow('browsers')}
              csvName="browsers"
            />
            <ListPanel
              title="Crawlers and bots"
              subtitle="Search engines, AI, health checks and scripts"
              keyLabel="Name"
              rows={panels.crawlers ?? []}
              columns={[hitsColumn, bandwidthColumn]}
              color={color(5)}
              note="Hours summarised before version 1.3.11 aren’t in this list."
              openRow={openRow('crawlers')}
              csvName="crawlers"
            />
            <ListPanel
              title="Operating systems"
              subtitle="From the User-Agent header"
              keyLabel="System"
              rows={panels.systems}
              columns={[visitorsColumn, shareColumn(panels.systems, (r) => r.visitors ?? r.hits)]}
              color={color(3)}
              csvName="operating-systems"
            />
            <ListPanel
              title="Countries"
              subtitle={
                !geoOn
                  ? 'Country lookup is off'
                  : report.geo.available
                    ? 'From the visitor IP, looked up when the hour is summarised (DB-IP Lite)'
                    : 'No country database on this server'
              }
              keyLabel="Country"
              rows={panels.countries}
              label={(r) => countryName(r.key)}
              columns={[visitorsColumn, shareColumn(panels.countries, (r) => r.visitors ?? r.hits)]}
              color={color(4)}
              empty={
                !geoOn
                  ? 'Turn on country lookup in settings to see countries.'
                  : !report.geo.available
                    ? 'The country database is missing (see WEB_ANALYTICS_GEOIP_DB), so countries are unknown.'
                    : undefined
              }
              note={
                geoOn ? (
                  <a
                    href={DB_IP_URL}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="text-accent-600 dark:text-accent-400"
                  >
                    {report.geo.attribution}
                  </a>
                ) : undefined
              }
              csvName="countries"
            />
            <HeatmapPanel
              hours={report.heatmap}
              accent={definition.colors.accent}
              now={loaded.at}
              timezone={timezone}
            />
            <ListPanel
              title="Static files"
              subtitle="By the extensions in settings"
              keyLabel="File"
              rows={panels.static}
              columns={[hitsColumn, bandwidthColumn]}
              color={color(1)}
              mono
              openRow={openRow('static')}
              csvName="static-files"
            />
            <ListPanel
              title="Virtual hosts"
              subtitle="From the Host header"
              keyLabel="Host"
              rows={panels.vhosts}
              columns={[
                hitsColumn,
                bandwidthColumn,
                {
                  label: '5xx',
                  value: (r) => formatShare(r.hits ? r.errors5xx / r.hits : 0),
                  csv: (r) => r.errors5xx,
                  tone: (r) =>
                    r.hits && r.errors5xx / r.hits >= 0.01
                      ? 'text-red-600 dark:text-red-400'
                      : undefined,
                },
              ]}
              color={color(2)}
              mono
              empty="No data to show. The selected sources don’t log the Host header."
              openRow={openRow('vhosts')}
              csvName="virtual-hosts"
            />
            <ListPanel
              title="Methods and protocols"
              subtitle="Request method, then HTTP version"
              keyLabel="Method"
              rows={methodRows}
              columns={[
                hitsColumn,
                {
                  label: 'Share',
                  value: (r) => (totals.requests ? formatShare(r.hits / totals.requests) : 'n/a'),
                  csv: (r) => (totals.requests ? (r.hits / totals.requests).toFixed(4) : ''),
                },
              ]}
              color={color(1)}
              mono
              openRow={(r) => openRow(r.key.startsWith('HTTP/') ? 'protocols' : 'methods')(r)}
              csvName="methods-and-protocols"
            />
            <ListPanel
              title="TLS"
              subtitle={
                selectedSources.length > noTls.length
                  ? `Protocol versions from ${names(selectedSources.filter((s) => s.hasTls))}`
                  : 'Protocol versions'
              }
              keyLabel="Version"
              rows={panels.tls}
              columns={[hitsColumn, shareColumn(panels.tls)]}
              color={color(3)}
              mono
              empty={
                noTls.length
                  ? 'No data to show. Add $ssl_protocol (Nginx) or %{SSL_PROTOCOL}x (Apache) to the log format.'
                  : undefined
              }
              note={
                panels.tls.length && noTls.length
                  ? `${names(noTls)} ${noTls.length === 1 ? 'doesn’t' : 'don’t'} log TLS, so ${
                      noTls.length === 1 ? 'its' : 'their'
                    } requests aren’t counted here.`
                  : undefined
              }
              openRow={openRow('tls')}
              csvName="tls"
            />
            <ListPanel
              title="Devices"
              subtitle="Desktop, mobile, tablet, from the User-Agent header"
              keyLabel="Device"
              rows={panels.devices}
              columns={[visitorsColumn, shareColumn(panels.devices, (r) => r.visitors ?? r.hits)]}
              color={color(5)}
              csvName="devices"
            />
          </div>
        </div>
      )}

      <p className="m-0 text-xs text-gray-500 dark:text-gray-400">
        {geoOn && (
          <>
            <a
              href={DB_IP_URL}
              target="_blank"
              rel="noopener noreferrer"
              className="text-accent-600 dark:text-accent-400"
            >
              IP geolocation by DB-IP
            </a>{' '}
            (CC BY 4.0).{' '}
          </>
        )}
        Visitors are distinct client address + browser; bots
        {report.excludeBots ? ' are left out' : ' are included'}.
      </p>

      {settingsDrawer}
    </div>
  );
};
