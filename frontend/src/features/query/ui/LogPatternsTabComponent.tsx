import { LoadingOutlined, SearchOutlined } from '@ant-design/icons';
import { Alert, Button, Input, Spin, Tooltip } from 'antd';
import dayjs from 'dayjs';
import React, { useEffect, useMemo, useState } from 'react';

import type { RuleRequest } from '../../../entity/alerting';
import { projectApi } from '../../../entity/projects';
import {
  type FieldValuesResponse,
  type PatternTrend,
  type PatternTrendsResponse,
  type QueryNode,
  queryApi,
} from '../../../entity/query';
import { columnTitle } from '../../../shared/lib';
import { useTheme } from '../../../shared/theme';
import { formatInTimezone, useDisplayTimezone } from '../../../shared/time';
import { Card, KpiTile, Sparkline } from '../../../shared/ui/v2';
import {
  INCOMPLETE_COUNTS,
  NOT_ENOUGH_HISTORY,
  type PatternFilter,
  andNodes,
  comparedWith,
  firstSeenText,
  formatCount,
  matchesPatternFilter,
  patternSamplingScope,
  samplingSuggestion,
  sortTrends,
  stackPatterns,
  trendChangeBadge,
} from '../lib/logInsights';
import { groupSimilarPatterns, isPatternGroup, manyPatternsHint } from '../lib/patternGroups';
import { LevelPillComponent } from './LevelPillComponent';
import { SegmentedControl, ShareBar, StackedColumns, TonePill } from './LogsViewTabs';
import { PatternGroupRowComponent } from './PatternGroupRowComponent';
import {
  ONLY_ADMINS_SAMPLE,
  SamplingRuleModalComponent,
  type SamplingTarget,
} from './SamplingRuleModalComponent';
import { SearchScopeComponent } from './SearchScopeComponent';
import type { TimeRange } from './TimeRangePickerComponent';
import { useInsightRange } from './useInsightRange';

interface Props {
  projectId: string;
  /** The search's query, applied to the patterns (null: every log). */
  query: QueryNode | null;
  searchText: string;
  /** What else narrows the patterns, such as hidden levels. */
  otherFilters?: string[];
  onClearFilters: () => void;
  /** Whether the user may change the project's sampling and alert rules. */
  canManage: boolean;
  /** Opens Alerts › New rule filled in for a pattern. */
  onCreateAlert?: (draft: Partial<RuleRequest>) => void;
  /** Show (or with exclude, hide) a pattern's logs on the Search tab over range. */
  onPatternFilter: (hash: string, exclude: boolean, range: TimeRange) => void;
}

const RANGES = [
  { value: '1h', label: 'Last hour', hours: 1 },
  { value: '3h', label: 'Last 3 hours', hours: 3 },
  { value: '24h', label: 'Last 24 hours', hours: 24 },
  { value: '7d', label: 'Last 7 days', hours: 24 * 7 },
];
const STACKED_PATTERNS = 6;
// The most the API lists: the biggest, and as many of each kind of change.
const LISTED_PATTERNS = 50;
const WHERE_FIELDS = ['service_name', 'k8s_pod_name', 'service_version'];
const WHERE_SAMPLE_ROWS = 20_000;
const PATTERN_HASH_FIELD = 'pattern_hash';

/** The trends with what was asked for, so another range's numbers never carry this one's name. */
interface LoadedTrends {
  response: PatternTrendsResponse;
  range: TimeRange;
  rangeText: string;
  query: QueryNode | null;
}

const patternNode = (hash: string): QueryNode => ({
  type: 'condition',
  condition: { field: PATTERN_HASH_FIELD, operator: 'equals', value: hash },
});

/** On one line: a JSON log's pattern is indented. */
const patternLine = (pattern: PatternTrend): string =>
  (pattern.pattern || pattern.hash).replace(/\s+/g, ' ');

/** Fires when the pattern logs in a 5-minute window. */
const patternAlertDraft = (pattern: PatternTrend): Partial<RuleRequest> => ({
  name: `Log pattern appears: ${patternLine(pattern).slice(0, 80)}`,
  enabled: true,
  source: 'logs',
  query: { logs: patternNode(pattern.hash) },
  comparison: '>',
  threshold: 0,
  windowSeconds: 300,
  intervalSeconds: 60,
  forSeconds: 0,
  repeatSeconds: 4 * 3600,
  summary: `Pattern ${patternLine(pattern)} logged again`,
});

/** Logs › Patterns: message patterns over time, new / spiking / dropping ones, and one pattern's details. */
export const LogPatternsTabComponent = ({
  projectId,
  query: searchQuery,
  searchText,
  otherFilters = [],
  onClearFilters,
  canManage,
  onCreateAlert,
  onPatternFilter,
}: Props): React.JSX.Element => {
  const { chartColors, definition } = useTheme();
  const [timezone] = useDisplayTimezone();
  const { range: askedRange, control, rangeText: askedText } = useInsightRange(RANGES, '3h');
  const [loaded, setLoaded] = useState<LoadedTrends | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [isLoading, setIsLoading] = useState(true);
  const [filter, setFilter] = useState<PatternFilter>('all');
  const [findText, setFindText] = useState('');
  // The text looked for in every message, not only in the listed patterns.
  const [searchAllText, setSearchAllText] = useState('');
  const [selectedHash, setSelectedHash] = useState<string | null>(null);
  const [where, setWhere] = useState<Record<string, FieldValuesResponse | null>>({});
  const [samplingTarget, setSamplingTarget] = useState<SamplingTarget | null>(null);
  const [bytesPerLine, setBytesPerLine] = useState(0);
  const [retentionDays, setRetentionDays] = useState<number>();
  const [openGroups, setOpenGroups] = useState<string[]>([]);

  const askedQuery = useMemo(
    () =>
      andNodes(
        searchQuery,
        searchAllText
          ? {
              type: 'condition',
              condition: { field: 'message', operator: 'contains', value: searchAllText },
            }
          : null,
      ),
    [searchQuery, searchAllText],
  );
  // Everything on screen is of the range and search it was loaded for.
  const response = loaded?.response ?? null;
  const range = loaded?.range ?? askedRange;
  const rangeText = loaded?.rangeText ?? askedText;
  const query = loaded ? loaded.query : askedQuery;
  const isOutdated = loaded !== null && (range !== askedRange || query !== askedQuery);
  const rangeMs = { from: range.from.valueOf(), to: range.to.valueOf() };

  const openSampling = (pattern: PatternTrend) => {
    setSamplingTarget({
      hash: pattern.hash,
      patternText: pattern.pattern,
      level: pattern.level,
      ...patternSamplingScope(pattern, rangeMs, rangeText, query !== null),
    });
    queryApi
      .getProjectStats(projectId)
      .then((stats) =>
        setBytesPerLine(
          stats.totalLogs > 0 ? (stats.totalSizeMb * 1024 * 1024) / stats.totalLogs : 0,
        ),
      )
      .catch(() => setBytesPerLine(0));
    projectApi
      .getProject(projectId)
      .then((project) => setRetentionDays(project.maxLogsLifeDays))
      .catch(() => setRetentionDays(undefined));
  };

  useEffect(() => {
    const abort = new AbortController();
    setIsLoading(true);
    setError(null);
    queryApi
      .getPatternTrends(
        projectId,
        {
          query: askedQuery,
          timeRange: { from: askedRange.from.toISOString(), to: askedRange.to.toISOString() },
          limit: LISTED_PATTERNS,
        },
        abort.signal,
      )
      .then((result) => {
        setLoaded({
          response: result,
          range: askedRange,
          rangeText: askedText,
          query: askedQuery,
        });
        setSelectedHash((prev) =>
          prev && result.patterns.some((p) => p.hash === prev)
            ? prev
            : (sortTrends(result.patterns)[0]?.hash ?? null),
        );
      })
      .catch((e: unknown) => {
        if (!abort.signal.aborted) setError(e instanceof Error ? e.message : String(e));
      })
      .finally(() => {
        if (!abort.signal.aborted) setIsLoading(false);
      });
    return () => abort.abort();
  }, [projectId, askedQuery, askedRange, askedText]);

  useEffect(() => {
    if (!selectedHash || !loaded) return;
    const abort = new AbortController();
    setWhere({});
    // After the trends and one at a time: a user may run only 3 log queries at once.
    const loadWhere = async () => {
      for (const field of WHERE_FIELDS) {
        const result = await queryApi
          .getFieldValues(
            projectId,
            {
              field,
              query: andNodes(loaded.query, patternNode(selectedHash)),
              timeRange: {
                from: loaded.range.from.toISOString(),
                to: loaded.range.to.toISOString(),
              },
              limit: 1,
              sampleRows: WHERE_SAMPLE_ROWS,
            },
            abort.signal,
          )
          .catch(() => null);
        if (abort.signal.aborted) return;
        setWhere((prev) => ({ ...prev, [field]: result }));
      }
    };
    void loadWhere();
    return () => abort.abort();
  }, [projectId, loaded, selectedHash]);

  const sorted = useMemo(() => (response ? sortTrends(response.patterns) : []), [response]);
  const stack = useMemo(
    () => (response ? stackPatterns(response, STACKED_PATTERNS) : []),
    [response],
  );
  const stackColor = (i: number, isOther: boolean) =>
    isOther ? definition.colors.muted : chartColors[i % chartColors.length];
  const rows = sorted.filter(
    (p) =>
      matchesPatternFilter(p, filter) &&
      (!findText ||
        searchAllText !== '' ||
        `${p.pattern} ${p.sample} ${p.services.join(' ')} ${p.workloads?.join(' ') ?? ''}`
          .toLowerCase()
          .includes(findText.toLowerCase())),
  );
  // A group's own patterns follow it once it is opened.
  const grouped = new Set<PatternTrend>();
  const tableRows = groupSimilarPatterns(rows).flatMap((row) => {
    if (!isPatternGroup(row) || !openGroups.includes(row.key)) return [row];
    row.patterns.forEach((p) => grouped.add(p));
    return [row, ...row.patterns];
  });
  const manyPatterns = response
    ? manyPatternsHint(
        response.distinct,
        (range.to.valueOf() - range.from.valueOf()) / 3_600_000,
        response.patterns,
      )
    : null;
  const biggest = Math.max(1, ...sorted.map((p) => p.count));
  const selected = sorted.find((p) => p.hash === selectedHash) ?? null;
  const compared = comparedWith(response ?? {}, rangeMs);
  const badgeOf = (pattern: PatternTrend) =>
    response?.notEnoughHistory
      ? ({ text: 'no baseline', tone: 'neutral' } as const)
      : trendChangeBadge(pattern);
  // A pattern that stopped has its lines in the compared window.
  const hasOnlyEarlierLines =
    selected !== null && selected.count === 0 && selected.yesterday > 0 && compared.to > 0;
  const formatTime = (iso: string) => formatInTimezone(new Date(iso).valueOf(), 'HH:mm', timezone);
  const axisLabels = response?.buckets.length
    ? [0, 1, 2, 3].map((i) => {
        const index = Math.round((i * (response.buckets.length - 1)) / 3);
        return formatInTimezone(
          new Date(response.buckets[index]).valueOf(),
          response.bucketMs >= 86_400_000 ? 'MMM D' : 'MMM D HH:mm',
          timezone,
        );
      })
    : [];

  const outdatedClass =
    isOutdated && isLoading ? 'pointer-events-none opacity-40 transition-opacity' : '';

  const kpi = (
    label: string,
    value: number,
    tag: string,
    tone: 'bad' | 'warn' | 'info' | 'neutral',
    note: string,
    key: PatternFilter,
  ) => (
    <div className={`grid min-w-0 rounded-2xl ${filter === key ? 'ring-accent-500 ring-2' : ''}`}>
      <KpiTile
        label={label}
        value={response ? value.toLocaleString() : 'n/a'}
        icon={<TonePill text={tag} tone={tone} />}
        note={note}
        onClick={() => setFilter(key)}
      />
    </div>
  );

  return (
    <div className="flex flex-col gap-4">
      <Card
        title="Patterns"
        subtitle={
          <>
            Message shapes from the per-minute pattern counts · {rangeText}
            {isOutdated && isLoading && <> · loading the {askedText}…</>}
            <SearchScopeComponent
              searchText={searchText}
              otherFilters={otherFilters}
              onClear={onClearFilters}
            />
          </>
        }
        extra={control}
      >
        {error && (
          <Alert
            type="error"
            showIcon
            message={isOutdated ? `${error}. Still showing the ${rangeText}.` : error}
            className="mb-3"
          />
        )}
        {response?.incomplete && (
          <Alert type="warning" showIcon className="mb-3" message={INCOMPLETE_COUNTS} />
        )}
        {response?.notEnoughHistory && (
          <Alert type="info" showIcon className="mb-3" message={NOT_ENOUGH_HISTORY} />
        )}
        {response?.partial && (
          <Alert
            type="info"
            showIcon
            className="mb-3"
            message="More patterns than one query counts: the smallest are left out."
          />
        )}
        {manyPatterns && (
          <Alert
            type="info"
            showIcon
            className="mb-3"
            message={`${response?.distinct.toLocaleString()} patterns in this range${manyPatterns.service ? `, most of the listed ones from ${manyPatterns.service}` : ''}. The messages probably hold names or other free text. Log those as fields to get fewer patterns.`}
          />
        )}
        {response?.patternVersionSince && (
          <Alert
            type="info"
            showIcon
            className="mb-3"
            message={`Patterns were regrouped on ${formatInTimezone(response.patternVersionSince, 'D MMM YYYY HH:mm', timezone)}: dates, addresses, URLs and colours no longer make a pattern each, JSON logs are told apart by their message, and health checks are a pattern of their own. Until a week after that, New and Dropping leave out patterns that only changed their grouping.`}
          />
        )}
        <section
          aria-label="Patterns"
          aria-busy={isOutdated && isLoading}
          className={`grid grid-cols-2 gap-3 lg:grid-cols-4 ${outdatedClass}`}
        >
          {kpi(
            'Patterns seen',
            response?.distinct ?? 0,
            'all',
            'neutral',
            'distinct message shapes in the range',
            'all',
          )}
          {kpi(
            'New',
            response?.newCount ?? 0,
            'new',
            'bad',
            'not seen in the previous 7 days',
            'new',
          )}
          {kpi(
            'Spiking',
            response?.spikeCount ?? 0,
            '×2 or more',
            'warn',
            compared.note,
            'spiking',
          )}
          {kpi(
            'Dropped',
            response?.dropCount ?? 0,
            '−50% or more',
            'info',
            'possibly a broken flow',
            'dropped',
          )}
        </section>
      </Card>

      <Card
        className={outdatedClass}
        title="What makes up the volume"
        subtitle={`Top ${STACKED_PATTERNS} patterns per bucket, from the per-minute pattern counts; the rest is "Other"`}
        extra={
          <span className="flex max-w-xl flex-wrap gap-x-3 gap-y-1 text-xs text-gray-500 dark:text-gray-400">
            {stack.map((s, i) => (
              <span key={s.hash ?? 'other'} className="inline-flex max-w-48 items-center gap-1.5">
                <i
                  className="h-2.5 w-2.5 shrink-0 rounded-sm"
                  style={{ background: stackColor(i, s.hash === null) }}
                />
                <span className="truncate font-mono" title={s.label}>
                  {s.label}
                </span>
              </span>
            ))}
          </span>
        }
      >
        {isLoading && !response ? (
          <div className="flex h-[150px] items-center justify-center">
            <Spin indicator={<LoadingOutlined spin />} />
          </div>
        ) : response && response.total > 0 ? (
          <>
            <StackedColumns
              label="Lines per bucket, stacked by pattern"
              columns={response.buckets.map((at, b) => ({
                key: at,
                title: columnTitle(
                  formatInTimezone(new Date(at).valueOf(), 'MMM D HH:mm', timezone),
                  stack.map((s) => ({
                    label: s.label.length > 80 ? `${s.label.slice(0, 80)}…` : s.label,
                    value: s.values[b] ?? 0,
                  })),
                  (value) => `${value.toLocaleString()} lines`,
                ),
                segments: stack.map((s, i) => ({
                  value: s.values[b] ?? 0,
                  color: stackColor(i, s.hash === null),
                })),
              }))}
            />
            <div className="mt-1 flex justify-between text-xs text-gray-500 dark:text-gray-400">
              {axisLabels.map((label, i) => (
                <span key={i}>{label}</span>
              ))}
            </div>
          </>
        ) : (
          <div className="py-10 text-center text-sm text-gray-500 dark:text-gray-400">
            No logs in this range
          </div>
        )}
      </Card>

      <div className={`flex flex-wrap items-start gap-4 ${outdatedClass}`}>
        <Card
          className="min-w-0 flex-[999_1_640px]"
          title="Patterns"
          subtitle={
            response
              ? `${rows.length} of ${response.distinct.toLocaleString()} patterns${
                  response.distinct > response.patterns.length
                    ? ` · the biggest ${LISTED_PATTERNS} and up to ${LISTED_PATTERNS} of each change`
                    : ''
                } · sorted by change, then volume`
              : undefined
          }
          extra={
            <>
              <Input
                size="small"
                allowClear
                prefix={<SearchOutlined />}
                placeholder="Find a pattern"
                aria-label="Find a pattern"
                value={findText}
                onChange={(e) => {
                  setFindText(e.target.value);
                  setSearchAllText('');
                }}
                style={{ width: 200 }}
              />
              <SegmentedControl
                label="Show"
                value={filter}
                onChange={setFilter}
                options={[
                  { value: 'all', label: 'All' },
                  { value: 'new', label: 'New' },
                  { value: 'spiking', label: 'Spiking' },
                  { value: 'dropped', label: 'Dropped' },
                ]}
              />
            </>
          }
        >
          {searchAllText && (
            <p className="m-0 mb-2 text-xs text-gray-500 dark:text-gray-400">
              Every message with <code className="font-mono">{searchAllText}</code> in it.{' '}
              <Button
                type="link"
                size="small"
                className="!h-auto !p-0 !text-xs"
                onClick={() => {
                  setSearchAllText('');
                  setFindText('');
                }}
              >
                Show all patterns
              </Button>
            </p>
          )}
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead>
                <tr className="text-left text-xs text-gray-500 dark:text-gray-400">
                  <th className="py-2 pr-3 font-medium">Pattern</th>
                  <th className="min-w-28 py-2 pr-3 font-medium">Trend</th>
                  <th className="py-2 pr-3 text-right font-medium">Lines</th>
                  <th className="min-w-24 py-2 pr-3 font-medium">Share</th>
                  <th className="py-2 pr-3 font-medium">First seen</th>
                  <th className="py-2 font-medium">Change</th>
                </tr>
              </thead>
              <tbody>
                {tableRows.map((p) => {
                  if (isPatternGroup(p)) {
                    return (
                      <PatternGroupRowComponent
                        key={p.key}
                        group={p}
                        total={response?.total ?? 0}
                        isOpen={openGroups.includes(p.key)}
                        onToggle={() =>
                          setOpenGroups((open) =>
                            open.includes(p.key)
                              ? open.filter((key) => key !== p.key)
                              : [...open, p.key],
                          )
                        }
                      />
                    );
                  }
                  const badge = badgeOf(p);
                  const isSelected = p.hash === selectedHash;
                  const color = chartColors[sorted.indexOf(p) % chartColors.length];
                  return (
                    <tr
                      key={p.hash}
                      className={`border-t border-gray-100 dark:border-gray-700/60 ${
                        isSelected ? 'bg-accent-500/10' : ''
                      }`}
                    >
                      <td className={`max-w-[360px] py-2 pr-3 ${grouped.has(p) ? 'pl-5' : ''}`}>
                        <button
                          type="button"
                          aria-pressed={isSelected}
                          onClick={() => setSelectedHash(p.hash)}
                          className="flex w-full min-w-0 cursor-pointer flex-col gap-0.5 text-left"
                        >
                          <span
                            className="truncate font-mono text-[12.5px] text-gray-900 dark:text-gray-100"
                            title={p.pattern || p.sample}
                          >
                            {p.pattern || p.sample || p.hash}
                          </span>
                          <span className="flex items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
                            <span className="truncate">
                              {p.services.join(', ') || p.workloads?.join(', ') || 'no service'}
                            </span>
                            <LevelPillComponent level={p.level} />
                          </span>
                        </button>
                      </td>
                      <td className="py-2 pr-3">
                        <Sparkline
                          values={p.series}
                          color={color}
                          height={24}
                          label={`${p.pattern} trend`}
                        />
                      </td>
                      <td className="py-2 pr-3 text-right font-mono">{p.count.toLocaleString()}</td>
                      <td className="py-2 pr-3">
                        <span className="flex items-center gap-1.5">
                          <ShareBar share={p.count / biggest} color={color} />
                          <span className="text-xs whitespace-nowrap text-gray-500 dark:text-gray-400">
                            {response && response.total > 0
                              ? `${((p.count / response.total) * 100).toFixed(1)}%`
                              : 'n/a'}
                          </span>
                        </span>
                      </td>
                      <td
                        className="py-2 pr-3 text-xs whitespace-nowrap text-gray-500 dark:text-gray-400"
                        title={p.previousWeek > 0 ? 'Seen in the 7 days before' : undefined}
                      >
                        {response ? firstSeenText(p, response.buckets, formatTime) : 'n/a'}
                      </td>
                      <td className="py-2">
                        <TonePill text={badge.text} tone={badge.tone} />
                      </td>
                    </tr>
                  );
                })}
                {response && rows.length === 0 && (
                  <tr>
                    <td
                      colSpan={6}
                      className="py-8 text-center text-sm text-gray-500 dark:text-gray-400"
                    >
                      {isLoading ? (
                        <Spin indicator={<LoadingOutlined spin />} />
                      ) : findText.trim() && !searchAllText ? (
                        <span className="inline-flex flex-wrap items-center justify-center gap-2">
                          Not among the listed patterns
                          <Button
                            size="small"
                            onClick={() => {
                              setFilter('all');
                              setSearchAllText(findText.trim());
                            }}
                          >
                            Search all
                          </Button>
                        </span>
                      ) : (
                        'No patterns match'
                      )}
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        </Card>

        <Card
          className="min-w-0 flex-[1_1_340px]"
          title="Pattern"
          subtitle={
            selected ? (
              <span className="font-mono break-all">{selected.pattern || selected.hash}</span>
            ) : (
              'Pick a pattern'
            )
          }
          extra={
            selected && <TonePill text={badgeOf(selected).text} tone={badgeOf(selected).tone} />
          }
        >
          {selected && (
            <div className="flex flex-col gap-3">
              <div className="grid grid-cols-3 gap-2 text-sm">
                <span className="flex flex-col">
                  <span className="text-xs text-gray-500 dark:text-gray-400">Lines</span>
                  <b className="font-semibold">{selected.count.toLocaleString()}</b>
                </span>
                <span className="flex flex-col">
                  <span className="text-xs text-gray-500 dark:text-gray-400">First seen</span>
                  <b className="font-semibold">
                    {response ? firstSeenText(selected, response.buckets, formatTime) : 'n/a'}
                  </b>
                </span>
                <span className="flex flex-col">
                  <span className="text-xs text-gray-500 dark:text-gray-400">Baseline</span>
                  <b className="font-semibold">
                    {response?.notEnoughHistory
                      ? 'too little history'
                      : selected.yesterday > 0
                        ? `${selected.yesterday.toLocaleString()} lines ${compared.earlier}`
                        : selected.previousWeek > 0
                          ? `${formatCount(selected.previousWeek)} in the 7 days before`
                          : 'not seen before'}
                  </b>
                </span>
              </div>
              <strong className="text-[13px] font-semibold">Sample</strong>
              <span className="rounded-lg bg-gray-50 px-2 py-1.5 font-mono text-xs break-all dark:bg-gray-900/60">
                {selected.sample || 'n/a'}
              </span>
              <strong className="text-[13px] font-semibold">Where it comes from</strong>
              {WHERE_FIELDS.map((field) => {
                const result = where[field];
                const top = result?.values[0];
                const share = top && result.matchedRows > 0 ? top.count / result.matchedRows : 0;
                return (
                  <span key={field} className="flex flex-col gap-1">
                    <span className="flex justify-between gap-2 text-[13px]">
                      <span className="truncate font-mono">
                        {field} = {result === undefined ? '…' : (top?.value ?? 'n/a')}
                      </span>
                      <span className="text-gray-500 dark:text-gray-400">
                        {top ? `${Math.round(share * 100)}%` : ''}
                      </span>
                    </span>
                    <ShareBar share={share} color={definition.colors.accent} />
                  </span>
                );
              })}
              <span className="flex flex-wrap gap-1.5">
                <Button
                  size="small"
                  type="primary"
                  onClick={() =>
                    onPatternFilter(
                      selected.hash,
                      false,
                      hasOnlyEarlierLines
                        ? { from: dayjs(compared.from), to: dayjs(compared.to) }
                        : range,
                    )
                  }
                >
                  {hasOnlyEarlierLines ? 'Show the earlier logs' : 'Show these logs'}
                </Button>
                <Button size="small" onClick={() => onPatternFilter(selected.hash, true, range)}>
                  Hide this pattern
                </Button>
                {onCreateAlert && (
                  <Tooltip
                    title={canManage ? undefined : 'Only project admins can add alert rules'}
                  >
                    <Button
                      size="small"
                      disabled={!canManage}
                      onClick={() => onCreateAlert(patternAlertDraft(selected))}
                    >
                      Alert when it appears
                    </Button>
                  </Tooltip>
                )}
                <Tooltip
                  title={
                    !canManage
                      ? ONLY_ADMINS_SAMPLE
                      : samplingSuggestion({ level: selected.level }).keep === null
                        ? 'Not offered for error lines'
                        : 'Keep only a share of this pattern at ingest'
                  }
                >
                  <Button
                    size="small"
                    disabled={
                      !canManage || samplingSuggestion({ level: selected.level }).keep === null
                    }
                    onClick={() => openSampling(selected)}
                  >
                    Sampling…
                  </Button>
                </Tooltip>
              </span>
            </div>
          )}
        </Card>
      </div>

      {samplingTarget && (
        <SamplingRuleModalComponent
          projectId={projectId}
          target={samplingTarget}
          bytesPerLine={bytesPerLine}
          retentionDays={retentionDays}
          initialKeep={samplingSuggestion(samplingTarget).keep ?? 10}
          onClose={() => setSamplingTarget(null)}
          onSaved={() => setSamplingTarget(null)}
        />
      )}
    </div>
  );
};
