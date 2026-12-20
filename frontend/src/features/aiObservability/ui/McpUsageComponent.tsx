import { LoadingOutlined, ReloadOutlined } from '@ant-design/icons';
import { Alert, Button, Segmented, Spin, Table, Tooltip } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import React, { useEffect, useMemo, useState } from 'react';

import { type McpUsage, type McpUsageRow, mcpUsageApi } from '../../../entity/aiUsage';
import { Card, KpiTile } from '../../../shared/ui/v2';
import { type TimeRange, TimeRangePickerComponent } from '../../query';
import { formatCount, formatMs, formatPercent, formatTime } from '../lib/format';
import { mcpFailureLabel } from '../lib/mcpUsage';
import { InfoTip } from './bits';

interface Props {
  /** Administrators can switch to everyone's calls. */
  isAdmin: boolean;
}

type Breakdown = 'tools' | 'users' | 'clients' | 'projects';

const BREAKDOWNS: { value: Breakdown; label: string; keyTitle: string }[] = [
  { value: 'tools', label: 'Tools', keyTitle: 'Tool or resource' },
  { value: 'users', label: 'Users', keyTitle: 'User' },
  { value: 'clients', label: 'Clients', keyTitle: 'Client' },
  { value: 'projects', label: 'Projects', keyTitle: 'Site / project' },
];

const rowColumns = (keyTitle: string): ColumnsType<McpUsageRow> => [
  { title: keyTitle, dataIndex: 'key', ellipsis: true, render: (key: string) => key || '(none)' },
  { title: 'Calls', dataIndex: 'calls', align: 'right', render: formatCount },
  {
    title: 'Failed',
    key: 'failed',
    align: 'right',
    render: (_, row) => {
      const rate = row.calls ? row.failed / row.calls : 0;
      return (
        <span className={rate >= 0.05 ? 'text-[var(--v2-red)]' : undefined}>
          {formatPercent(rate)}
        </span>
      );
    },
  },
  { title: 'Refused', dataIndex: 'refused', align: 'right', render: formatCount },
  { title: 'Users', dataIndex: 'users', align: 'right', render: formatCount },
  {
    title: 'p95',
    dataIndex: 'p95Ms',
    align: 'right',
    render: (value: number) => (value ? formatMs(value) : '-'),
  },
  { title: 'Last call', dataIndex: 'lastSeen', render: (value: number) => formatTime(value) },
];

export const McpUsageComponent = ({ isAdmin }: Props): React.JSX.Element => {
  const [timeRange, setTimeRange] = useState<TimeRange | null>(null);
  const [everyone, setEveryone] = useState(isAdmin);
  const [breakdown, setBreakdown] = useState<Breakdown>('tools');
  const [usage, setUsage] = useState<McpUsage | null>(null);
  const [isLoading, setIsLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshToken, setRefreshToken] = useState(0);

  const range = useMemo(
    () =>
      timeRange ? { from: timeRange.from.toISOString(), to: timeRange.to.toISOString() } : null,
    [timeRange],
  );

  useEffect(() => {
    if (!range) return;
    let cancelled = false;
    setIsLoading(true);
    mcpUsageApi
      .getUsage({ ...range, all: isAdmin && everyone })
      .then((response) => {
        if (cancelled) return;
        setUsage(response);
        setError(null);
      })
      .catch((e: Error) => !cancelled && setError(e.message))
      .finally(() => !cancelled && setIsLoading(false));
    return () => {
      cancelled = true;
    };
  }, [range, everyone, isAdmin, refreshToken]);

  const summary = usage?.summary;
  const chosen = BREAKDOWNS.find((item) => item.value === breakdown) ?? BREAKDOWNS[0];
  const trend = usage?.timeseries.map((point) => point.calls) ?? [];
  const failedTrend = usage?.timeseries.map((point) => point.failed) ?? [];

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center gap-2">
        <div className="mr-auto min-w-[260px] flex-1 text-xs text-gray-500 dark:text-gray-400">
          Calls AI assistants made to Obzly&apos;s MCP server, from the audit log. Arguments are
          never recorded.
        </div>
        {isAdmin && (
          <Segmented
            size="small"
            value={everyone ? 'all' : 'mine'}
            onChange={(value) => setEveryone(value === 'all')}
            options={[
              { value: 'all', label: 'Everyone' },
              { value: 'mine', label: 'My calls' },
            ]}
          />
        )}
        <TimeRangePickerComponent compact defaultPreset="72h" onChange={setTimeRange} />
        <Tooltip title="Refresh">
          <Button
            size="small"
            icon={<ReloadOutlined />}
            aria-label="Refresh"
            onClick={() => setRefreshToken((token) => token + 1)}
          />
        </Tooltip>
      </div>

      {error && <Alert type="error" showIcon title={error} />}

      {!usage && isLoading && (
        <div className="flex justify-center p-12">
          <Spin indicator={<LoadingOutlined spin />} />
        </div>
      )}

      {usage && summary && summary.calls === 0 && (
        <Card className="px-5 py-10 text-center" bodyClassName="flex flex-col items-center gap-2">
          <strong className="text-base font-semibold text-gray-900 dark:text-gray-50">
            No MCP calls in this range
          </strong>
          <p className="m-0 max-w-[60ch] text-sm text-gray-600 dark:text-gray-300">
            Connect an AI assistant under Profile, AI assistant access, and its calls show up here.
          </p>
        </Card>
      )}

      {usage && summary && summary.calls > 0 && (
        <div className={`flex flex-col gap-4 ${isLoading ? 'opacity-60' : ''}`}>
          <section
            aria-label="MCP totals"
            className="grid grid-cols-[repeat(auto-fit,minmax(170px,1fr))] gap-4"
          >
            <KpiTile label="Calls" value={formatCount(summary.calls)} trend={trend} />
            <KpiTile
              label="Users"
              value={formatCount(summary.users)}
              note={`${formatCount(summary.tokens)} token${summary.tokens === 1 ? '' : 's'} or apps`}
            />
            <KpiTile
              label="Failed"
              value={formatPercent(summary.failed / summary.calls)}
              note={`${formatCount(summary.failed)} calls`}
              trend={failedTrend}
              color="var(--v2-red)"
            />
            <KpiTile
              label="Refused"
              value={formatCount(summary.refused)}
              note="Outside a token's sites, projects or toolsets"
            />
            <KpiTile
              label="p95 duration"
              value={summary.p95Ms ? formatMs(summary.p95Ms) : '-'}
              note={summary.p50Ms ? `p50 ${formatMs(summary.p50Ms)}` : undefined}
              icon={
                <InfoTip
                  label="p95 duration"
                  text="Durations are recorded for calls made on v1.3.4 or later."
                />
              }
            />
          </section>

          <Card
            title="Breakdown"
            extra={
              <Segmented
                size="small"
                value={breakdown}
                onChange={(value) => setBreakdown(value as Breakdown)}
                options={BREAKDOWNS.map(({ value, label }) => ({ value, label }))}
              />
            }
          >
            <Table<McpUsageRow>
              size="small"
              rowKey="key"
              columns={rowColumns(chosen.keyTitle)}
              dataSource={usage[breakdown]}
              pagination={{ pageSize: 10, hideOnSinglePage: true }}
              scroll={{ x: 'max-content' }}
            />
          </Card>

          {usage.failures.length > 0 && (
            <Card title="Why calls failed">
              <ul className="m-0 flex list-none flex-col p-0">
                {usage.failures.map((row) => (
                  <li
                    key={row.key}
                    className="flex items-center gap-3 border-t border-gray-200 py-2 text-[13px] first:border-t-0 dark:border-gray-700"
                  >
                    <span className="min-w-0 flex-1 text-gray-900 dark:text-gray-50">
                      {mcpFailureLabel(row.key)}
                    </span>
                    <span className="w-20 text-right font-mono tabular-nums">
                      {formatCount(row.calls)}
                    </span>
                    <span className="w-40 text-right text-xs text-gray-500 dark:text-gray-400">
                      {formatTime(row.lastSeen)}
                    </span>
                  </li>
                ))}
              </ul>
            </Card>
          )}
        </div>
      )}
    </div>
  );
};
