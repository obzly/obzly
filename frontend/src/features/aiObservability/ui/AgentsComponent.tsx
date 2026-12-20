import { LoadingOutlined, ReloadOutlined } from '@ant-design/icons';
import { Alert, Button, Spin, Table, Tooltip } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import dayjs from 'dayjs';
import React, { useEffect, useMemo, useState } from 'react';

import {
  type LlmAgentRow,
  type LlmAgentRun,
  type LlmAgentTool,
  type LlmAgentsResponse,
  type LlmConversation,
  aiUsageApi,
} from '../../../entity/aiUsage';
import { Card, KpiTile } from '../../../shared/ui/v2';
import { type TimeRange, TimeRangePickerComponent } from '../../query';
import { formatCount, formatMs, formatPercent, formatTime, formatUsd } from '../lib/format';
import { errorRate } from '../lib/llmApps';
import { Pill } from './bits';

interface Props {
  projectId: string;
  onOpenDataSources: () => void;
  onOpenTrace: (traceId: string, at: string) => void;
}

const costText = (cost: number | null, unpriced: boolean) => {
  if (cost === null) return unpriced ? 'no price set' : '-';
  return unpriced ? `${formatUsd(cost)}+` : formatUsd(cost);
};

const rateCell = (errors: number, total: number) => {
  const rate = errorRate(errors, total);
  return (
    <span className={rate >= 0.05 ? 'text-[var(--v2-red)]' : undefined}>{formatPercent(rate)}</span>
  );
};

const agentColumns = (loopRepeats: number): ColumnsType<LlmAgentRow> => [
  { title: 'Agent', dataIndex: 'name', render: (name: string) => name || '(unnamed)' },
  { title: 'Runs', dataIndex: 'runs', align: 'right', render: formatCount },
  { title: 'Failed', key: 'failed', align: 'right', render: (_, r) => rateCell(r.failed, r.runs) },
  { title: 'p50', dataIndex: 'p50Ms', align: 'right', render: formatMs },
  { title: 'p95', dataIndex: 'p95Ms', align: 'right', render: formatMs },
  {
    title: 'Model calls / run',
    key: 'llm',
    align: 'right',
    render: (_, r) => (r.runs ? (r.llmCalls / r.runs).toFixed(1) : '-'),
  },
  {
    title: 'Tool calls / run',
    key: 'tools',
    align: 'right',
    render: (_, r) => (r.runs ? (r.toolCalls / r.runs).toFixed(1) : '-'),
  },
  {
    title: 'Tool errors',
    key: 'toolErrors',
    align: 'right',
    render: (_, r) => rateCell(r.toolErrors, r.toolCalls),
  },
  {
    title: (
      <Tooltip title={`Runs that called one tool ${loopRepeats} times or more`}>Loops</Tooltip>
    ),
    dataIndex: 'loops',
    align: 'right',
    render: (loops: number) =>
      loops ? <span className="text-[var(--v2-orange)]">{formatCount(loops)}</span> : '0',
  },
  {
    title: 'Cost / run',
    key: 'costPerRun',
    align: 'right',
    render: (_, r) => (r.costUsd !== null && r.runs ? formatUsd(r.costUsd / r.runs) : '-'),
  },
  {
    title: 'Est. cost',
    key: 'cost',
    align: 'right',
    render: (_, r) => costText(r.costUsd, r.unpriced),
  },
];

const toolColumns: ColumnsType<LlmAgentTool> = [
  { title: 'Tool', dataIndex: 'name', render: (name: string) => name || '(unnamed)' },
  { title: 'Calls', dataIndex: 'calls', align: 'right', render: formatCount },
  { title: 'Errors', key: 'errors', align: 'right', render: (_, t) => rateCell(t.errors, t.calls) },
  { title: 'p95', dataIndex: 'p95Ms', align: 'right', render: formatMs },
  { title: 'In runs', dataIndex: 'runs', align: 'right', render: formatCount },
];

const conversationColumns: ColumnsType<LlmConversation> = [
  {
    title: 'Conversation',
    dataIndex: 'id',
    ellipsis: true,
    render: (id: string) => <span className="font-mono text-xs">{id}</span>,
  },
  { title: 'Runs', dataIndex: 'runs', align: 'right', render: formatCount },
  {
    title: 'Tokens',
    key: 'tokens',
    align: 'right',
    render: (_, c) => formatCount(c.inputTokens + c.outputTokens),
  },
  {
    title: 'Est. cost',
    key: 'cost',
    align: 'right',
    render: (_, c) => costText(c.costUsd, c.unpriced),
  },
];

export const AgentsComponent = ({
  projectId,
  onOpenDataSources,
  onOpenTrace,
}: Props): React.JSX.Element => {
  const [timeRange, setTimeRange] = useState<TimeRange | null>(null);
  const [data, setData] = useState<LlmAgentsResponse | null>(null);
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
      .getLlmAgents(projectId, range)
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

  const totals = useMemo(() => {
    const agents = data?.agents ?? [];
    const sum = (value: (row: LlmAgentRow) => number) =>
      agents.reduce((total, row) => total + value(row), 0);
    const priced = agents.filter((row) => row.costUsd !== null);
    return {
      runs: sum((r) => r.runs),
      failed: sum((r) => r.failed),
      toolCalls: sum((r) => r.toolCalls),
      toolErrors: sum((r) => r.toolErrors),
      loops: sum((r) => r.loops),
      cost: priced.length ? priced.reduce((total, r) => total + (r.costUsd ?? 0), 0) : null,
    };
  }, [data]);

  const runColumns: ColumnsType<LlmAgentRun> = [
    {
      title: 'Started',
      dataIndex: 'started',
      render: (started: number) => (
        <span className="font-mono text-xs tabular-nums">{formatTime(started)}</span>
      ),
    },
    { title: 'Agent', dataIndex: 'agent', render: (agent: string) => agent || '(unnamed)' },
    {
      title: '',
      key: 'state',
      render: (_, run) => (
        <div className="flex gap-1">
          {run.failed && <Pill tone="bad">failed</Pill>}
          {run.loop && (
            <Tooltip title={`One tool called ${run.mostToolRepeats} times in this run`}>
              <Pill tone="warn">loop</Pill>
            </Tooltip>
          )}
        </div>
      ),
    },
    { title: 'Duration', dataIndex: 'durationMs', align: 'right', render: formatMs },
    { title: 'Model calls', dataIndex: 'llmCalls', align: 'right', render: formatCount },
    {
      title: 'Tool calls',
      key: 'tools',
      align: 'right',
      render: (_, run) =>
        run.toolErrors ? `${run.toolCalls} (${run.toolErrors} failed)` : formatCount(run.toolCalls),
    },
    {
      title: 'Est. cost',
      key: 'cost',
      align: 'right',
      render: (_, run) => costText(run.costUsd, run.unpricedTokens),
    },
    {
      title: '',
      key: 'open',
      render: (_, run) => (
        <Button
          type="link"
          size="small"
          onClick={() => onOpenTrace(run.traceId, dayjs(run.started).toISOString())}
        >
          Open trace
        </Button>
      ),
    },
  ];

  const hasData = !!data && data.agents.length > 0;

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center gap-2">
        <div className="mr-auto min-w-[260px] flex-1 text-xs text-gray-500 dark:text-gray-400">
          Agent runs (<code>invoke_agent</code> spans) with the model and tool calls inside them
        </div>
        <TimeRangePickerComponent compact defaultPreset="24h" onChange={setTimeRange} />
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
            No agent runs in this range
          </strong>
          <p className="m-0 max-w-[60ch] text-sm text-gray-600 dark:text-gray-300">
            Agents show up when their framework emits <code>invoke_agent</code> and{' '}
            <code>execute_tool</code> spans with <code>gen_ai.agent.name</code>: the OpenAI Agents
            SDK, LangGraph, CrewAI, the Strands and Semantic Kernel instrumentations, and others.
          </p>
          <Button type="primary" onClick={onOpenDataSources}>
            Open Data Sources
          </Button>
        </Card>
      )}

      {data && hasData && (
        <div className={`flex flex-col gap-4 ${isLoading ? 'opacity-60' : ''}`}>
          <section
            aria-label="Agent totals"
            className="grid grid-cols-[repeat(auto-fit,minmax(170px,1fr))] gap-4"
          >
            <KpiTile
              label="Runs"
              value={formatCount(totals.runs)}
              note={`${data.agents.length} agent${data.agents.length === 1 ? '' : 's'}`}
            />
            <KpiTile
              label="Failed runs"
              value={formatPercent(errorRate(totals.failed, totals.runs))}
              note={`${formatCount(totals.failed)} runs`}
            />
            <KpiTile
              label="Tool errors"
              value={formatPercent(errorRate(totals.toolErrors, totals.toolCalls))}
              note={`${formatCount(totals.toolCalls)} tool calls`}
            />
            <KpiTile
              label="Loops"
              value={formatCount(totals.loops)}
              note={`runs calling one tool ${data.loopRepeats}+ times`}
              color={totals.loops ? 'var(--v2-orange)' : undefined}
            />
            <KpiTile
              label="Est. cost"
              value={totals.cost === null ? '-' : formatUsd(totals.cost)}
              note="model calls inside runs"
            />
          </section>

          <Card title="Agents">
            <Table<LlmAgentRow>
              size="small"
              rowKey="name"
              columns={agentColumns(data.loopRepeats)}
              dataSource={data.agents}
              pagination={{ pageSize: 10, hideOnSinglePage: true }}
              scroll={{ x: 'max-content' }}
            />
          </Card>

          <div className="grid gap-4 lg:grid-cols-2">
            <Card title="Tools">
              <Table<LlmAgentTool>
                size="small"
                rowKey="name"
                columns={toolColumns}
                dataSource={data.tools}
                pagination={{ pageSize: 10, hideOnSinglePage: true }}
                scroll={{ x: 'max-content' }}
                locale={{ emptyText: 'No execute_tool spans' }}
              />
            </Card>
            <Card title="Costliest conversations" subtitle="gen_ai.conversation.id across runs">
              <Table<LlmConversation>
                size="small"
                rowKey="id"
                columns={conversationColumns}
                dataSource={data.conversations}
                pagination={{ pageSize: 10, hideOnSinglePage: true }}
                scroll={{ x: 'max-content' }}
                locale={{ emptyText: 'No runs carry a conversation id' }}
              />
            </Card>
          </div>

          <Card title="Runs to look at" subtitle="Failed runs first, then the slowest">
            <Table<LlmAgentRun>
              size="small"
              rowKey={(run) => `${run.traceId}/${run.started}`}
              columns={runColumns}
              dataSource={data.runs}
              pagination={{ pageSize: 10, hideOnSinglePage: true }}
              scroll={{ x: 'max-content' }}
            />
          </Card>
        </div>
      )}
    </div>
  );
};
