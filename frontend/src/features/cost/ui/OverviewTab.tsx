import { App, Button, Empty, Popconfirm, Segmented, Table, Tooltip } from 'antd';
import dayjs from 'dayjs';
import { useCallback, useEffect, useMemo, useState } from 'react';

import { cloudConnectionsApi } from '../../../entity/cloud';
import {
  type CostAnomaly,
  type CostDimension,
  type ExploreResponse,
  costApi,
} from '../../../entity/cost';
import { Card, RankedList } from '../../../shared/ui/v2';
import { type ChartColors, EChart, baseOption } from '../../synthetics';
import { valueLabel } from '../lib/explorer';
import { PROJECTION_NOTE, formatChange, formatMoney, formatMoneyCompact } from '../lib/format';
import {
  type CostSite,
  type MergedSummary,
  type SiteOutcome,
  type SiteSource,
  failuresBySite,
  mergeExplore,
  mergeSummary,
  noneAnswered,
} from '../lib/merge';
import { addDays, resolveRange } from '../lib/ranges';
import { fanOut } from '../lib/sites';
import { isSourceGone, missingDays } from '../lib/sources';
import { trendTooltip } from '../lib/trendTooltip';
import { DimensionIcon, IconLabel, ProviderMark } from './CloudIcon';
import { Loading, SiteErrors, SourceBadge, TileRow, TipTile } from './parts';

interface Props {
  sites: CostSite[];
  refresh: number;
  /** Opens the Explorer grouped by a dimension, filtered to a value when one is given. */
  onExplore: (groupBy: CostDimension, filter?: { dimension: CostDimension; value: string }) => void;
  onManageCloud?: () => void;
  /** Opens Budgets & anomalies. */
  onAnomalies?: () => void;
}

interface Data {
  summary: MergedSummary;
  outcomes: SiteOutcome<unknown>[];
  /** No Site answered: there may well be cost. */
  unknown: boolean;
  anomalies: (CostAnomaly & { siteName: string })[];
  services: ExploreResponse;
  accounts: ExploreResponse;
}

const TOP = 6;

const removalKey = (source: SiteSource) =>
  `${source.siteId}/${source.projectId}/${source.connectionId}`;

export const OverviewTab = ({ sites, refresh, onExplore, onManageCloud, onAnomalies }: Props) => {
  const [data, setData] = useState<Data>();
  const [currency, setCurrency] = useState<string>();
  const [days, setDays] = useState<30 | 90>(30);
  const [connections, setConnections] = useState<string[]>();
  const [removed, setRemoved] = useState<string[]>([]);
  const { message } = App.useApp();
  const canManage = !!onManageCloud;

  useEffect(() => {
    if (!canManage) return;
    cloudConnectionsApi
      .list()
      .then((list) => setConnections(list.map((connection) => connection.id)))
      .catch(() => setConnections(undefined));
  }, [canManage, refresh]);

  const removeSource = async (source: SiteSource) => {
    try {
      await costApi.removeConnection(source.siteId, source.projectId, source.connectionId);
      setRemoved((keys) => [...keys, removalKey(source)]);
      message.success(`Removing the cost data of “${source.connectionName}”`);
    } catch (reason) {
      message.error((reason as Error).message);
    }
  };

  useEffect(() => {
    const controller = new AbortController();
    const load = async () => {
      const summaries = await fanOut(sites, (siteId) => costApi.summary(siteId, controller.signal));
      const summary = mergeSummary(summaries);
      const month = resolveRange('mtd', summary.today);
      const top = (groupBy: CostDimension) =>
        fanOut(sites, (siteId) =>
          costApi.explore(
            siteId,
            { ...month, granularity: 'monthly', groupBy, metric: 'effective', filters: {} },
            controller.signal,
          ),
        );
      const [services, accounts, anomalies] = await Promise.all([
        top('service'),
        top('account'),
        fanOut(sites, (siteId) =>
          costApi.anomalies(siteId, addDays(summary.today, -89), summary.today, controller.signal),
        ),
      ]);
      if (controller.signal.aborted) return;
      setData({
        summary,
        outcomes: failuresBySite([
          { name: 'cost', outcomes: summaries },
          { name: 'top services', outcomes: services },
          { name: 'top accounts', outcomes: accounts },
          { name: 'anomalies', outcomes: anomalies },
        ]),
        unknown: noneAnswered(summaries),
        services: mergeExplore(services),
        accounts: mergeExplore(accounts),
        anomalies: anomalies.flatMap((outcome) =>
          (outcome.value ?? []).map((anomaly) => ({ ...anomaly, siteName: outcome.site.siteName })),
        ),
      });
    };
    void load();
    return () => controller.abort();
  }, [sites, refresh]);

  const current = useMemo(
    () =>
      data?.summary.currencies.find((summary) => summary.currency === currency) ??
      data?.summary.currencies[0],
    [data, currency],
  );
  const money = useCallback(
    (amount: number) => formatMoney(amount, current?.currency ?? 'USD'),
    [current],
  );

  const trend = useCallback(
    (colors: ChartColors) => {
      const points = (current?.daily ?? []).slice(-days);
      const flagged = new Map(
        (data?.anomalies ?? [])
          .filter((anomaly) => anomaly.currency === current?.currency)
          .map((anomaly) => [anomaly.day, anomaly]),
      );
      return {
        ...baseOption(colors),
        grid: { left: 8, right: 16, top: 16, bottom: 8, containLabel: true },
        legend: { show: false },
        tooltip: {
          ...baseOption(colors).tooltip,
          trigger: 'axis' as const,
          formatter: (params: unknown) => {
            const [first] = params as { dataIndex: number }[];
            const point = points[first?.dataIndex ?? -1];
            if (!point) return '';
            return trendTooltip(point, flagged.get(point.day), money, colors.status.bad);
          },
        },
        xAxis: {
          type: 'category' as const,
          data: points.map((point) => point.day.slice(5)),
          axisLabel: { color: colors.text, fontSize: 11, hideOverlap: true },
          axisLine: { lineStyle: { color: colors.axis } },
        },
        yAxis: {
          type: 'value' as const,
          axisLabel: {
            color: colors.text,
            fontSize: 11,
            formatter: (value: number) => formatMoneyCompact(value, current?.currency ?? 'USD'),
          },
          splitLine: { lineStyle: { color: colors.split } },
        },
        series: [
          {
            type: 'bar' as const,
            data: points.map((point) => ({
              value: point.amount,
              itemStyle: { color: colors.accent, opacity: point.estimated ? 0.45 : 1 },
            })),
          },
          {
            // Anomalies as dots over their day's bar.
            type: 'line' as const,
            data: points.map((point) => (flagged.has(point.day) ? point.amount : null)),
            lineStyle: { width: 0 },
            symbol: 'circle',
            symbolSize: 9,
            itemStyle: { color: colors.status.bad },
            tooltip: { show: false },
          },
        ],
      };
    },
    [current, data, days, money],
  );

  if (!data) return <Loading />;

  const { summary } = data;
  if (data.unknown) return <SiteErrors outcomes={data.outcomes} />;
  if (summary.sources.length === 0 && summary.currencies.length === 0) {
    return (
      <>
        <SiteErrors outcomes={data.outcomes} />
        <Empty
          className="py-12"
          description="No cost data yet. Turn on Cost for a cloud connection; the probe delivers the first days within minutes (billing API) or once the first export lands."
        >
          {onManageCloud && (
            <Button type="primary" onClick={onManageCloud}>
              Cloud connections
            </Button>
          )}
        </Empty>
      </>
    );
  }

  const ranked = (response: ExploreResponse, dimension: CostDimension) =>
    (response.currencies.find((block) => block.currency === current?.currency)?.rows ?? [])
      .slice(0, TOP)
      .map((row) => ({
        key: row.key || '__none',
        label: (
          <IconLabel icon={<DimensionIcon dimension={dimension} value={row.key} />}>
            {valueLabel(dimension, row.key, row.label)}
          </IconLabel>
        ),
        value: row.total,
        display: money(row.total),
        onClick: () =>
          dimension === 'service'
            ? onExplore('resource', { dimension: 'service', value: row.key })
            : onExplore('service', { dimension: 'account', value: row.key }),
      }));
  const isGone = (source: SiteSource) => isSourceGone(source, connections, new Date());
  const estimatedDays = (current?.daily ?? []).filter((point) => point.estimated).length;
  const lastMonthName = dayjs(summary.today).subtract(1, 'month').format('MMMM');
  const compared = current?.compared;
  const change = compared ? formatChange(compared.monthToDate, compared.lastMonth) : '';
  // This month's days so far, for the month-to-date tile's trend.
  const monthDays = (current?.daily ?? [])
    .filter((point) => point.day >= `${summary.today.slice(0, 8)}01`)
    .map((point) => point.amount);

  return (
    <div className="flex flex-col gap-4">
      <SiteErrors outcomes={data.outcomes} />
      {summary.currencies.length > 1 && (
        <div className="flex items-center gap-2 text-sm text-gray-600 dark:text-gray-300">
          Currency
          <Segmented
            size="small"
            aria-label="Currency"
            value={current?.currency}
            onChange={(value) => setCurrency(value as string)}
            options={summary.currencies.map((item) => item.currency)}
          />
          <span className="text-xs text-gray-500 dark:text-gray-400">
            Amounts in different currencies are never added together.
          </span>
        </div>
      )}

      {current && (
        <TileRow label="Summary">
          <TipTile
            label="Month to date"
            tooltip="Effective (amortized) cost, so a reservation's upfront fee is spread over its term"
            value={money(current.monthToDate)}
            change={
              change
                ? {
                    text: change,
                    // More spend than last month is bad news, less is good.
                    tone: compared!.monthToDate > compared!.lastMonth ? 'bad' : 'good',
                  }
                : undefined
            }
            note={
              change
                ? `${change} vs last month, up to ${dayjs(compared!.through).format('MMM D')}`
                : 'Effective (amortized) cost'
            }
            trend={monthDays}
          />
          <TipTile
            label="Month-end forecast"
            value={
              current.forecast !== undefined ? (
                money(current.forecast)
              ) : (
                <span className="text-gray-400 dark:text-gray-500">Not available</span>
              )
            }
            note={
              current.forecast !== undefined
                ? PROJECTION_NOTE[current.forecastMethod ?? 'forecast']
                : 'Too few complete days to go by yet'
            }
          />
          <TipTile
            label="Last month"
            value={money(current.lastMonth)}
            tooltip={
              current.lastMonthFinal
                ? 'Every provider has finalised these days'
                : 'Some days are estimated or not yet finalised by the provider'
            }
            note={`${lastMonthName}, ${
              current.lastMonthFinal
                ? 'final'
                : current.lastMonth === 0
                  ? 'no data'
                  : 'can still change'
            }`}
          />
          <TipTile
            label="Open anomalies"
            value={summary.openAnomalies}
            change={summary.openAnomalies > 0 ? { text: 'review', tone: 'bad' } : undefined}
            note={
              summary.currencies.length > 1
                ? 'Last 90 days, all currencies, see Budgets & anomalies'
                : 'Last 90 days, see Budgets & anomalies'
            }
            onClick={onAnomalies}
          />
        </TileRow>
      )}

      <Card
        title="Daily cost"
        subtitle={
          estimatedDays
            ? `Lighter bars are estimated: the provider can still change them (${estimatedDays} day${estimatedDays === 1 ? '' : 's'}). Red dots are anomalies.`
            : 'Red dots are anomalies.'
        }
        extra={
          <Segmented
            size="small"
            aria-label="Days shown"
            value={days}
            onChange={(value) => setDays(value as 30 | 90)}
            options={[
              { value: 30, label: '30 days' },
              { value: 90, label: '90 days' },
            ]}
          />
        }
      >
        <EChart option={trend} height={260} />
      </Card>

      <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
        <Card
          title="Top services"
          subtitle="Month to date"
          extra={
            <Button size="small" type="link" onClick={() => onExplore('service')}>
              Explore
            </Button>
          }
        >
          <RankedList rows={ranked(data.services, 'service')} empty="No cost" />
        </Card>
        <Card
          title="Top accounts"
          subtitle="Month to date"
          extra={
            <Button size="small" type="link" onClick={() => onExplore('account')}>
              Explore
            </Button>
          }
        >
          <RankedList rows={ranked(data.accounts, 'account')} empty="No cost" />
        </Card>
      </div>

      <Card title="Data status" subtitle="What each connection's cost source last delivered">
        <Table<SiteSource>
          size="small"
          pagination={false}
          rowKey={(source) =>
            `${source.siteId}/${source.projectId}/${source.connectionId}/${source.source}`
          }
          dataSource={summary.sources}
          scroll={{ x: 'max-content' }}
          columns={[
            {
              title: 'Connection',
              dataIndex: 'connectionName',
              render: (name: string, source) => (
                <IconLabel icon={<ProviderMark provider={source.provider} />}>
                  {name}
                  {source.retired && (
                    <Tooltip title="Deleted, or its cost is read another way now. Days another connection has too are removed; the rest stays as history.">
                      <span className="ml-2 text-xs text-gray-500 dark:text-gray-400">
                        No longer connected
                      </span>
                    </Tooltip>
                  )}
                </IconLabel>
              ),
            },
            ...(sites.length > 1 ? [{ title: 'Site', dataIndex: 'siteName' }] : []),
            {
              title: 'Source',
              dataIndex: 'source',
              render: (source: SiteSource['source']) => <SourceBadge source={source} />,
            },
            {
              title: 'Days covered',
              render: (_, source) =>
                source.coveredFrom ? (
                  <span className="flex flex-col">
                    <span>
                      {source.coveredFrom} to {source.coveredTo}
                    </span>
                    {source.missing?.length ? (
                      <span className="text-xs text-amber-700 dark:text-amber-400">
                        Missing {missingDays(source.missing)}
                      </span>
                    ) : null}
                  </span>
                ) : (
                  '-'
                ),
            },
            {
              title: 'Final through',
              render: (_, source) => (
                <Tooltip title="Later days are estimated until the provider closes them">
                  {source.finalThrough ?? '-'}
                </Tooltip>
              ),
            },
            {
              title: 'Delivered',
              render: (_, source) => (
                <Tooltip title={dayjs(source.deliveredAt).format('YYYY-MM-DD HH:mm')}>
                  {dayjs(source.deliveredAt).fromNow()}
                </Tooltip>
              ),
            },
            ...(canManage && summary.sources.some((source) => isGone(source))
              ? [
                  {
                    title: '',
                    key: 'actions',
                    render: (_: unknown, source: SiteSource) => {
                      if (!isGone(source)) return null;
                      if (source.removing || removed.includes(removalKey(source))) {
                        return (
                          <span className="text-xs text-gray-500 dark:text-gray-400">
                            Removing…
                          </span>
                        );
                      }
                      return (
                        <Popconfirm
                          title={`Remove the cost data of “${source.connectionName}”?`}
                          description="All its days, anomalies and recommendations are deleted, also those no other connection has. This can't be undone."
                          okText="Remove"
                          okButtonProps={{ danger: true }}
                          styles={{ root: { maxWidth: 360 } }}
                          onConfirm={() => removeSource(source)}
                        >
                          <Button size="small" type="text" danger>
                            Remove data
                          </Button>
                        </Popconfirm>
                      );
                    },
                  },
                ]
              : []),
          ]}
        />
      </Card>
    </div>
  );
};
