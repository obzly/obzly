import { LoadingOutlined, ReloadOutlined } from '@ant-design/icons';
import { Alert, Button, Segmented, Spin, Table, Tooltip } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import dayjs from 'dayjs';
import React, { useEffect, useMemo, useState } from 'react';

import {
  type CodingAgentBreakdown,
  type CodingAgentName,
  type CodingAgentRow,
  type CodingAgentsResponse,
  aiUsageApi,
} from '../../../entity/aiUsage';
import { Card, KpiTile } from '../../../shared/ui/v2';
import { type TimeRange, TimeRangePickerComponent } from '../../query';
import { formatCount, formatMs, formatPercent, formatUsd } from '../lib/format';
import { errorRate } from '../lib/llmApps';
import { InfoTip } from './bits';

interface Props {
  projectId: string;
  onOpenDataSources: () => void;
  onOpenPrices: () => void;
}

type BreakdownKey = 'users' | 'models' | 'tools';

const AGENT_LABELS: Record<CodingAgentName, string> = {
  codex: 'Codex CLI',
  gemini_cli: 'Gemini CLI',
};

const breakdownColumns = (key: BreakdownKey): ColumnsType<CodingAgentBreakdown> => [
  {
    title: 'Agent',
    dataIndex: 'agent',
    render: (agent: CodingAgentName) => AGENT_LABELS[agent] ?? agent,
  },
  {
    title: key === 'users' ? 'User' : key === 'models' ? 'Model' : 'Tool',
    dataIndex: 'key',
    ellipsis: true,
    render: (value: string) => value || '(none)',
  },
  {
    title: key === 'tools' ? 'Calls' : 'Requests',
    dataIndex: 'requests',
    align: 'right',
    render: formatCount,
  },
  ...(key === 'tools'
    ? [
        {
          title: 'Failed',
          key: 'failures',
          align: 'right' as const,
          render: (_: unknown, row: CodingAgentBreakdown) =>
            formatPercent(errorRate(row.failures, row.requests)),
        },
      ]
    : [
        {
          title: 'Errors',
          dataIndex: 'failures',
          align: 'right' as const,
          render: formatCount,
        },
        {
          title: 'Tokens',
          dataIndex: 'tokens',
          align: 'right' as const,
          render: formatCount,
        },
        {
          title: 'Est. cost',
          key: 'cost',
          align: 'right' as const,
          render: (_: unknown, row: CodingAgentBreakdown) =>
            row.costUsd === null ? '-' : formatUsd(row.costUsd),
        },
      ]),
];

const AgentCard = ({
  row,
  onOpenPrices,
}: {
  row: CodingAgentRow;
  onOpenPrices: () => void;
}): React.JSX.Element => (
  <Card
    title={AGENT_LABELS[row.agent] ?? row.agent}
    subtitle={`${formatCount(row.sessions)} sessions · ${formatCount(row.users)} users · last seen ${dayjs(row.lastSeen).fromNow()}`}
  >
    <div className="grid grid-cols-[repeat(auto-fit,minmax(150px,1fr))] gap-4">
      <KpiTile
        label="Requests"
        value={formatCount(row.requests)}
        note={`${formatCount(row.prompts)} prompts`}
      />
      <KpiTile
        label="Tokens"
        value={formatCount(row.inputTokens + row.outputTokens)}
        note={[
          row.cachedTokens && `${formatCount(row.cachedTokens)} cached`,
          row.reasoningTokens && `${formatCount(row.reasoningTokens)} reasoning`,
        ]
          .filter(Boolean)
          .join(' · ')}
      />
      <KpiTile
        label="Est. cost"
        value={row.costUsd === null ? '-' : formatUsd(row.costUsd)}
        icon={
          <InfoTip
            label="Est. cost"
            text={
              row.costSource === 'reported'
                ? "Codex's own estimate (codex.turn_cost)."
                : 'From the model prices in Settings.'
            }
          />
        }
        note={row.unpricedModels.length ? `no price: ${row.unpricedModels.join(', ')}` : undefined}
      />
      <KpiTile
        label="Errors"
        value={formatCount(row.errors)}
        note={
          row.requests
            ? `${formatPercent(errorRate(row.errors, row.requests))} of requests`
            : undefined
        }
      />
      <KpiTile
        label="Tool calls"
        value={formatCount(row.toolCalls)}
        note={`${formatPercent(errorRate(row.toolFailures, row.toolCalls))} failed`}
      />
      {row.p95Ms > 0 && <KpiTile label="p95 response" value={formatMs(row.p95Ms)} />}
    </div>
    {row.unpricedModels.length > 0 && (
      <Button type="link" size="small" className="!mt-2 !p-0" onClick={onOpenPrices}>
        Set model prices
      </Button>
    )}
  </Card>
);

export const CodingAgentsComponent = ({
  projectId,
  onOpenDataSources,
  onOpenPrices,
}: Props): React.JSX.Element => {
  const [timeRange, setTimeRange] = useState<TimeRange | null>(null);
  const [data, setData] = useState<CodingAgentsResponse | null>(null);
  const [breakdown, setBreakdown] = useState<BreakdownKey>('users');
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
    aiUsageApi
      .getCodingAgents(projectId, range)
      .then((response) => {
        if (cancelled) return;
        setData(response);
        setError(null);
      })
      .catch((e: Error) => !cancelled && setError(e.message))
      .finally(() => !cancelled && setIsLoading(false));
    return () => {
      cancelled = true;
    };
  }, [projectId, range, refreshToken]);

  const hasData = !!data && data.agents.length > 0;

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center gap-2">
        <div className="mr-auto min-w-[260px] flex-1 text-xs text-gray-500 dark:text-gray-400">
          Codex CLI and Gemini CLI, from their OpenTelemetry events. Claude Code has its own view.
        </div>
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

      {!data && isLoading && (
        <div className="flex justify-center p-12">
          <Spin indicator={<LoadingOutlined spin />} />
        </div>
      )}

      {data && !hasData && (
        <Card
          className="items-center px-5 py-10 text-center"
          bodyClassName="flex flex-col items-center gap-3"
        >
          <strong className="text-base font-semibold text-gray-900 dark:text-gray-50">
            No Codex or Gemini CLI events in this range
          </strong>
          <p className="m-0 max-w-[60ch] text-sm text-gray-600 dark:text-gray-300">
            Turn on their OpenTelemetry export and point it at this project: Data Sources has the
            settings for both.
          </p>
          <Button type="primary" onClick={onOpenDataSources}>
            Open Data Sources
          </Button>
        </Card>
      )}

      {data && hasData && (
        <div className={`flex flex-col gap-4 ${isLoading ? 'opacity-60' : ''}`}>
          {data.agents.map((row) => (
            <AgentCard key={row.agent} row={row} onOpenPrices={onOpenPrices} />
          ))}
          <Card
            title="Breakdown"
            extra={
              <Segmented
                size="small"
                value={breakdown}
                onChange={(value) => setBreakdown(value as BreakdownKey)}
                options={[
                  { value: 'users', label: 'Users' },
                  { value: 'models', label: 'Models' },
                  { value: 'tools', label: 'Tools' },
                ]}
              />
            }
          >
            <Table<CodingAgentBreakdown>
              size="small"
              rowKey={(row) => `${row.agent}/${row.key}`}
              columns={breakdownColumns(breakdown)}
              dataSource={data[breakdown]}
              pagination={{ pageSize: 10, hideOnSinglePage: true }}
              scroll={{ x: 'max-content' }}
            />
          </Card>
        </div>
      )}
    </div>
  );
};
