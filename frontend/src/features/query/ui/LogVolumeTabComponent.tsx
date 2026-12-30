import { LoadingOutlined } from '@ant-design/icons';
import { Alert, App, Button, Popconfirm, Spin } from 'antd';
import dayjs from 'dayjs';
import React, { useEffect, useState } from 'react';

import { type LogSampleRule, type LogSampleStats, projectApi } from '../../../entity/projects';
import {
  type NoisyPattern,
  type VolumeResponse,
  type VolumeService,
  queryApi,
} from '../../../entity/query';
import { columnTitle } from '../../../shared/lib';
import { useTheme } from '../../../shared/theme';
import { formatInTimezone } from '../../../shared/time';
import { Card, KpiTile } from '../../../shared/ui/v2';
import {
  INCOMPLETE_COUNTS,
  formatBytes,
  formatCount,
  formatRate,
  samplingPreview,
  samplingSuggestion,
  savingDaysText,
} from '../lib/logInsights';
import { levelColor } from '../lib/logLevels';
import {
  dayTrend,
  linesOf,
  noisyClauses,
  rankNoisy,
  ruleInEffect,
  sentPerDay,
  sourceClauses,
  sourceLabel,
  statsOf,
  withoutRule,
} from '../lib/samplingRules';
import { saveSampleRules } from '../lib/saveSampleRules';
import { SegmentedControl, ShareBar, StackedColumns, TonePill } from './LogsViewTabs';
import {
  ALWAYS_KEPT,
  ONLY_ADMINS_SAMPLE,
  SamplingRuleModalComponent,
  type SamplingTarget,
} from './SamplingRuleModalComponent';
import type { TimeRange } from './TimeRangePickerComponent';

interface Props {
  projectId: string;
  /** Whether the user may add sampling rules. */
  canManage: boolean;
  /** Back to Search on these clauses over range. */
  onOpenLogs: (clauses: string[], range: TimeRange) => void;
}

const DAY_CHOICES = [7, 14, 31];
const DAY_MS = 86_400_000;
// Listed before "Show all".
const LISTED_SERVICES = 10;

const lastDays = (days: number): TimeRange => ({
  from: dayjs().subtract(days, 'day'),
  to: dayjs(),
});

const serviceLabel = (s: { name: string; workload?: boolean; other?: boolean }): string => {
  if (s.other || !s.workload) return s.name || 'no service';
  return `${s.name} (workload)`;
};

/** A service's last 7 full days against the 7 before. */
const weekChange = (s: VolumeService): string => {
  if (s.previous7Days === undefined) return 'n/a';
  if (s.previous7Days === 0) return s.last7Days > 0 ? 'new' : 'n/a';
  const change = Math.round((s.last7Days / s.previous7Days - 1) * 100);
  return `${change > 0 ? '+' : change < 0 ? '−' : ''}${Math.abs(change)}%`;
};

/** What a rule removed lately; '' on Sites that don't count it. */
const ruleNote = (
  rule: LogSampleRule,
  own: LogSampleStats | undefined,
  all: LogSampleStats[] | null | undefined,
): string => {
  const scope = rule.pattern
    ? ''
    : `for ${sourceLabel(rule.service)}, ${rule.level || 'any level'} · `;
  if (!all) return scope.replace(/ · $/, '');
  if (!own) return `${scope}matched nothing in 24 h`;
  const lastMatched = dayjs(own.lastMatchedAt).fromNow();
  return `${scope}removed ${formatCount(own.removed)} lines in 24 h, last matched ${lastMatched}`;
};

/** Logs › Volume & noise: lines per day by service, by level, the noisiest patterns and sampling rules for them. */
export const LogVolumeTabComponent = ({
  projectId,
  canManage,
  onOpenLogs,
}: Props): React.JSX.Element => {
  const { message } = App.useApp();
  const { chartColors, definition } = useTheme();
  const [response, setResponse] = useState<VolumeResponse | null>(null);
  const [loadedAt, setLoadedAt] = useState(0);
  const [error, setError] = useState<string | null>(null);
  const [isLoading, setIsLoading] = useState(true);
  const [measure, setMeasure] = useState<'lines' | 'bytes'>('lines');
  const [days, setDays] = useState(14);
  const [showAllServices, setShowAllServices] = useState(false);
  const [rules, setRules] = useState<LogSampleRule[] | null>(null);
  const [stats, setStats] = useState<LogSampleStats[] | null | undefined>(undefined);
  const [ruleFor, setRuleFor] = useState<{
    target: SamplingTarget;
    keep: number;
    bytesPerLine: number;
    editing?: LogSampleRule;
  } | null>(null);

  const loadRules = () => {
    projectApi
      .getRetentionPolicies(projectId)
      .then((policies) => {
        const logs = policies.find((p) => p.signal === 'logs');
        setRules(logs?.sampleRules ?? []);
        setStats(logs?.sampleStats);
      })
      .catch(() => setRules(null));
  };

  const removeRule = async (rule: LogSampleRule) => {
    try {
      await saveSampleRules(projectId, (saved) => withoutRule(saved, rule));
      message.success('Sampling rule removed. New lines are kept again.');
      loadRules();
    } catch (e: unknown) {
      message.error(e instanceof Error ? e.message : 'Failed to remove the sampling rule');
    }
  };

  useEffect(() => {
    const abort = new AbortController();
    setIsLoading(true);
    setError(null);
    queryApi
      .getVolume(projectId, days, abort.signal)
      .then((result) => {
        setResponse(result);
        setLoadedAt(Date.now());
      })
      .catch((e: unknown) => {
        if (!abort.signal.aborted) setError(e instanceof Error ? e.message : String(e));
      })
      .finally(() => {
        if (!abort.signal.aborted) setIsLoading(false);
      });
    return () => abort.abort();
  }, [projectId, days]);

  useEffect(loadRules, [projectId]);

  const isOutdated = isLoading && response !== null && response.days.length !== days;
  const outdatedClass = isOutdated ? 'pointer-events-none opacity-40 transition-opacity' : '';
  const bytesPerLine = response?.bytesPerLine ?? 0;
  const sizeOf = (s: { bytesPerLine?: number }) => s.bytesPerLine || bytesPerLine;
  const scaleOf = (s: { bytesPerLine?: number }) => (measure === 'bytes' ? sizeOf(s) : 1);
  const levelsTotal = response?.levels.reduce((sum, l) => sum + l.count, 0) ?? 0;
  // Seconds since 00:00 UTC (the day the backend counts "today" in) when loaded.
  const secondsToday = Math.max((loadedAt % 86_400_000) / 1000, 1);
  const todayChange =
    response && response.yesterdaySoFar > 0
      ? (response.today / response.yesterdaySoFar - 1) * 100
      : null;
  const rowOf = (pattern: NoisyPattern) => {
    const rule = rules && ruleInEffect(rules, linesOf(pattern));
    const ruleStats = rule ? statsOf(stats, rule) : undefined;
    const suggestion = samplingSuggestion(pattern);
    // Nothing to win for a pattern that stopped, or that a rule already cuts as much.
    const keep =
      pattern.perDay === 0 || (rule && rule.rate * 100 <= (suggestion.keep ?? 100))
        ? null
        : suggestion.keep;
    const saves =
      keep === null
        ? null
        : samplingPreview(
            {
              storedPerDay: pattern.perDay,
              sentPerDay: sentPerDay(pattern.perDay, rule, ruleStats),
            },
            keep,
            sizeOf(pattern),
            response?.retentionDays,
          ).savedBytes;
    return { pattern, rule, ruleStats, suggestion, keep, saves };
  };
  const noisy = rankNoisy(response?.noisy ?? [], measure, bytesPerLine).map(rowOf);
  // Of every pattern reported, so the tile doesn't change with the measure.
  const suggested = (response?.noisy ?? []).map(rowOf).filter((n) => n.keep !== null);
  const couldSave = bytesPerLine > 0 ? suggested.reduce((sum, n) => sum + (n.saves ?? 0), 0) : null;
  const removedToday = stats?.reduce((sum, s) => sum + s.removed, 0) ?? 0;
  const services = response?.topServices ?? [];
  const linesTotal = response?.services.reduce((sum, s) => sum + s.total, 0) ?? 0;
  // Its own day is only partly stored, so days before it are grey.
  const oldest = response?.oldestStored ? Date.parse(response.oldestStored) : null;
  const isBeforeLogs = (day: string) => oldest !== null && Date.parse(day) + DAY_MS <= oldest;
  const serviceColor = (i: number, other?: boolean) =>
    other ? definition.colors.muted : chartColors[i % chartColors.length];

  const openRule = (
    { pattern, rule }: { pattern: NoisyPattern; rule: LogSampleRule | null },
    keep: number,
    isEdit: boolean,
  ) =>
    setRuleFor({
      keep,
      bytesPerLine: sizeOf(pattern),
      editing: isEdit && rule ? rule : undefined,
      target: {
        hash: pattern.hash,
        hashes: pattern.hashes,
        patternText: pattern.pattern,
        service: pattern.source ?? pattern.service,
        level: pattern.level,
        perDay: pattern.perDay,
      },
    });

  return (
    <div className="flex flex-col gap-4">
      {error && (
        <Alert
          type="error"
          showIcon
          message={response ? `${error}. Still showing ${response.days.length} days.` : error}
        />
      )}
      {response?.partial && (
        <Alert
          type="info"
          showIcon
          message="More groups than one query counts: the smallest are left out."
        />
      )}
      {response?.incomplete && <Alert type="warning" showIcon message={INCOMPLETE_COUNTS} />}
      <section aria-label="Volume" className="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <KpiTile
          label="Lines today"
          value={response ? formatCount(response.today) : 'n/a'}
          change={
            todayChange === null
              ? undefined
              : {
                  text: `${todayChange >= 0 ? '+' : '−'}${Math.abs(Math.round(todayChange))}%`,
                  tone: 'neutral',
                }
          }
          note={
            response
              ? `${formatRate(response.today / secondsToday)} on average (UTC day); against yesterday at this time`
              : undefined
          }
        />
        <KpiTile
          label="Stored today"
          value={
            response && bytesPerLine > 0 ? `≈ ${formatBytes(response.today * bytesPerLine)}` : 'n/a'
          }
          icon={<TonePill text="compressed" tone="neutral" />}
          note="rough, from the project's average stored line size"
        />
        <KpiTile
          label="Stored in total"
          value={response ? formatBytes(response.storedBytes) : 'n/a'}
          icon={<TonePill text="all retention" tone="neutral" />}
          note="log lines only; counts for fast charts not included"
        />
        <KpiTile
          label="Could save"
          value={couldSave === null ? 'n/a' : formatBytes(couldSave)}
          change={{
            text: `${suggested.length} suggestion${suggested.length === 1 ? '' : 's'}`,
            tone: suggested.length > 0 ? 'good' : 'neutral',
          }}
          note={`rough, ${savingDaysText(response?.retentionDays)}; none of it error lines`}
        />
      </section>

      <div className="grid gap-4 lg:grid-cols-3">
        <Card
          className="lg:col-span-2"
          bodyClassName={outdatedClass}
          title={
            measure === 'lines' ? 'Lines per day by service' : 'Stored bytes per day by service'
          }
          subtitle={`Last ${response?.days.length ?? days} days (UTC) · stacked${measure === 'bytes' ? ' · rough, from the size of recent lines' : ''}${isOutdated ? ` · loading ${days} days…` : ''}`}
          extra={
            <>
              <SegmentedControl
                label="Days"
                value={days}
                onChange={setDays}
                options={DAY_CHOICES.map((d) => ({ value: d, label: `${d} days` }))}
              />
              <SegmentedControl
                label="Measure"
                value={measure}
                onChange={setMeasure}
                options={[
                  { value: 'lines', label: 'Lines' },
                  { value: 'bytes', label: 'Bytes' },
                ]}
              />
            </>
          }
        >
          {isLoading && !response ? (
            <div className="flex h-[150px] items-center justify-center">
              <Spin indicator={<LoadingOutlined spin />} />
            </div>
          ) : response && measure === 'bytes' && bytesPerLine === 0 ? (
            <div className="py-10 text-center text-sm text-gray-500 dark:text-gray-400">
              No stored size yet (n/a)
            </div>
          ) : response ? (
            <>
              <StackedColumns
                gap={6}
                label={`Daily log volume by service for ${response.days.length} days`}
                columns={response.days.map((at, d) => ({
                  key: at,
                  muted: isBeforeLogs(at),
                  title: isBeforeLogs(at)
                    ? `${formatInTimezone(new Date(at).valueOf(), 'MMM D', 'UTC')}: older days deleted or not collected yet`
                    : columnTitle(
                        formatInTimezone(new Date(at).valueOf(), 'MMM D', 'UTC'),
                        response.services.map((s) => ({
                          label: serviceLabel(s),
                          value: s.counts[d] * scaleOf(s),
                        })),
                        measure === 'bytes'
                          ? (value) => `≈ ${formatBytes(value)}`
                          : (value) => `${value.toLocaleString()} lines`,
                      ),
                  segments: response.services.map((s, i) => ({
                    value: s.counts[d] * scaleOf(s),
                    color: serviceColor(i, s.other),
                  })),
                }))}
              />
              <div className="mt-1 flex justify-between text-xs text-gray-500 dark:text-gray-400">
                <span>
                  {formatInTimezone(new Date(response.days[0]).valueOf(), 'MMM D', 'UTC')}
                </span>
                <span>today</span>
              </div>
              <div className="mt-2 flex flex-wrap gap-x-3 gap-y-1 text-xs text-gray-500 dark:text-gray-400">
                {response.services.map((s, i) => (
                  <span key={s.name + i} className="inline-flex items-center gap-1.5">
                    <i
                      className="h-2.5 w-2.5 rounded-sm"
                      style={{ background: serviceColor(i, s.other) }}
                    />
                    {serviceLabel(s)}
                  </span>
                ))}
                {response.days.some(isBeforeLogs) && (
                  <span className="inline-flex items-center gap-1.5">
                    <i className="h-2.5 w-2.5 rounded-sm bg-gray-200 dark:bg-gray-700" />
                    older days deleted or not collected yet
                  </span>
                )}
              </div>
              {removedToday > 0 && (
                <p className="m-0 mt-2 text-xs text-gray-500 dark:text-gray-400">
                  Sampling rules removed {formatCount(removedToday)} lines in the last 24 hours.
                  They are not in these numbers, but Ingestion status counts them as received.
                </p>
              )}
            </>
          ) : null}
        </Card>
        <Card title="By level" subtitle="Share of lines, last 7 days">
          <div className="flex flex-col gap-3">
            {response?.levels.map((l) => (
              <span key={l.name} className="flex flex-col gap-1">
                <span className="flex justify-between text-[13px]">
                  <span>{l.name || 'unknown'}</span>
                  <span>
                    <strong className="font-semibold">{formatCount(l.count)}</strong>{' '}
                    <span className="text-xs text-gray-500 dark:text-gray-400">
                      {levelsTotal > 0 ? `${Math.round((l.count / levelsTotal) * 100)}%` : 'n/a'}
                    </span>
                  </span>
                </span>
                <ShareBar
                  share={levelsTotal > 0 ? l.count / levelsTotal : 0}
                  color={levelColor(l.name)}
                  className="h-2"
                />
              </span>
            ))}
            {response && response.levels.length === 0 && (
              <span className="text-sm text-gray-500 dark:text-gray-400">No logs in 7 days</span>
            )}
          </div>
        </Card>
      </div>

      {services.length > 0 && (
        <Card
          className={outdatedClass}
          title="Services"
          subtitle={`Most lines over the last ${response?.days.length ?? days} days${
            (response?.serviceCount ?? 0) > services.length
              ? ` · the biggest ${services.length} of ${response?.serviceCount?.toLocaleString()}`
              : ''
          }`}
        >
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead>
                <tr className="text-left text-xs text-gray-500 dark:text-gray-400">
                  <th className="py-2 pr-3 font-medium">Service</th>
                  <th className="py-2 pr-3 text-right font-medium">Lines</th>
                  <th className="py-2 pr-3 text-right font-medium">Share</th>
                  <th className="py-2 pr-3 text-right font-medium">Size (rough)</th>
                  <th
                    className="py-2 pr-3 text-right font-medium"
                    title="Last 7 full days against the 7 before"
                  >
                    Week on week
                  </th>
                  <th className="py-2 font-medium" />
                </tr>
              </thead>
              <tbody>
                {services.slice(0, showAllServices ? undefined : LISTED_SERVICES).map((s) => (
                  <tr
                    key={s.source ?? s.name}
                    className="border-t border-gray-100 dark:border-gray-700/60"
                  >
                    <td className="max-w-[320px] truncate py-2 pr-3" title={serviceLabel(s)}>
                      {serviceLabel(s)}
                    </td>
                    <td className="py-2 pr-3 text-right font-mono">{formatCount(s.total)}</td>
                    <td className="py-2 pr-3 text-right font-mono">
                      {linesTotal > 0 ? `${((s.total / linesTotal) * 100).toFixed(1)}%` : 'n/a'}
                    </td>
                    <td className="py-2 pr-3 text-right font-mono">
                      {sizeOf(s) > 0 ? formatBytes(s.total * sizeOf(s)) : 'n/a'}
                    </td>
                    <td className="py-2 pr-3 text-right font-mono">{weekChange(s)}</td>
                    <td className="py-2 text-right whitespace-nowrap">
                      <Button
                        size="small"
                        onClick={() => onOpenLogs(sourceClauses(s.source ?? s.name), lastDays(1))}
                      >
                        Open in Logs
                      </Button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {services.length > LISTED_SERVICES && (
            <Button
              type="link"
              size="small"
              className="!px-0"
              onClick={() => setShowAllServices(!showAllServices)}
            >
              {showAllServices ? 'Show fewer' : `Show all ${services.length}`}
            </Button>
          )}
        </Card>
      )}

      <Card
        title="Noisiest patterns"
        subtitle={`Biggest by ${measure === 'bytes' ? 'stored size' : 'lines'} in the last 24 hours, with a suggestion; nothing changes until you add a rule`}
      >
        <div className="overflow-x-auto">
          <table className="w-full text-sm">
            <thead>
              <tr className="text-left text-xs text-gray-500 dark:text-gray-400">
                <th className="py-2 pr-3 font-medium">Pattern</th>
                <th className="py-2 pr-3 font-medium">Service</th>
                <th className="py-2 pr-3 text-right font-medium">Lines / day</th>
                <th className="py-2 pr-3 text-right font-medium">Stored / day (rough)</th>
                <th className="py-2 pr-3 font-medium">Suggestion</th>
                <th className="py-2 pr-3 text-right font-medium">Saves (rough)</th>
                <th className="py-2 font-medium" />
              </tr>
            </thead>
            <tbody>
              {noisy.map((row) => {
                const { pattern: n, rule, ruleStats, suggestion, keep, saves } = row;
                const trend = dayTrend(n);
                return (
                  <tr
                    key={`${n.hash}|${n.source ?? n.service}|${n.level}`}
                    className="border-t border-gray-100 dark:border-gray-700/60"
                  >
                    <td
                      className="max-w-[320px] truncate py-2 pr-3 font-mono text-[12.5px]"
                      title={n.pattern || n.sample}
                    >
                      {n.pattern || n.sample || n.hash}
                    </td>
                    <td className="py-2 pr-3">
                      {serviceLabel({ name: n.workload || n.service, workload: !!n.workload })}
                    </td>
                    <td className="py-2 pr-3 text-right font-mono whitespace-nowrap">
                      {trend && !(rule && n.perDay === 0) && (
                        <span
                          className="mr-1.5"
                          title={
                            n.usualPerDay === undefined
                              ? undefined
                              : `Usually ${formatCount(n.usualPerDay)} a day (the 6 days before)`
                          }
                        >
                          <TonePill text={trend.text} tone={trend.isMore ? 'warn' : 'neutral'} />
                        </span>
                      )}
                      {formatCount(n.perDay)}
                    </td>
                    <td className="py-2 pr-3 text-right font-mono">
                      {sizeOf(n) > 0 ? formatBytes(n.perDay * sizeOf(n)) : 'n/a'}
                    </td>
                    <td className="py-2 pr-3">
                      {rule ? (
                        <span className="flex flex-col gap-0.5">
                          <TonePill
                            className="self-start"
                            text={`${rule.pattern ? 'rule' : 'broader rule'} · keeps ${Math.round(rule.rate * 1000) / 10}%`}
                            tone="neutral"
                          />
                          <span className="text-xs text-gray-500 dark:text-gray-400">
                            {ruleNote(rule, ruleStats, stats)}
                          </span>
                          {keep !== null && (
                            <TonePill
                              className="self-start"
                              text={suggestion.label}
                              tone={suggestion.tone}
                            />
                          )}
                        </span>
                      ) : (
                        n.perDay > 0 && <TonePill text={suggestion.label} tone={suggestion.tone} />
                      )}
                    </td>
                    <td className="py-2 pr-3 text-right font-mono">
                      {keep === null ? '—' : formatBytes(saves)}
                    </td>
                    <td className="py-2 text-right whitespace-nowrap">
                      <span className="inline-flex gap-1.5">
                        <Button
                          size="small"
                          onClick={() =>
                            // One that stopped has its lines earlier in the week.
                            onOpenLogs(noisyClauses(n), lastDays(n.perDay > 0 ? 1 : 7))
                          }
                        >
                          Open in Logs
                        </Button>
                        {canManage && rule?.pattern && (
                          <>
                            <Button
                              size="small"
                              onClick={() => openRule(row, Math.round(rule.rate * 1000) / 10, true)}
                            >
                              Edit rule…
                            </Button>
                            <Popconfirm
                              title="Remove this rule?"
                              description="All new lines are kept again. Lines already removed can't be restored."
                              okText="Remove"
                              onConfirm={() => removeRule(rule)}
                            >
                              <Button size="small">Remove rule</Button>
                            </Popconfirm>
                          </>
                        )}
                        {canManage && !rule?.pattern && keep !== null && (
                          <Button size="small" onClick={() => openRule(row, keep, false)}>
                            Apply rule…
                          </Button>
                        )}
                      </span>
                    </td>
                  </tr>
                );
              })}
              {response && response.noisy.length === 0 && (
                <tr>
                  <td
                    colSpan={7}
                    className="py-8 text-center text-sm text-gray-500 dark:text-gray-400"
                  >
                    No logs in 7 days
                  </td>
                </tr>
              )}
            </tbody>
          </table>
        </div>
        <span className="text-xs text-gray-500 dark:text-gray-400">
          Suggestions by level: debug is dropped, info sampled to 10%, warnings to 25%; none for
          error lines. {ALWAYS_KEPT} Sizes are rough, from recent lines; savings are{' '}
          {savingDaysText(response?.retentionDays)}.{!canManage && ` ${ONLY_ADMINS_SAMPLE}.`}
        </span>
      </Card>

      {ruleFor && (
        <SamplingRuleModalComponent
          projectId={projectId}
          target={ruleFor.target}
          bytesPerLine={ruleFor.bytesPerLine}
          retentionDays={response?.retentionDays}
          initialKeep={ruleFor.keep}
          editing={ruleFor.editing}
          onClose={() => setRuleFor(null)}
          onSaved={() => {
            setRuleFor(null);
            loadRules();
          }}
        />
      )}
    </div>
  );
};
