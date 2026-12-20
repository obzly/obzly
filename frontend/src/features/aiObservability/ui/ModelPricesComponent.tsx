import { CheckOutlined, DeleteOutlined, LoadingOutlined, PlusOutlined } from '@ant-design/icons';
import { Alert, App, Button, Input, Popconfirm, Spin, Table, Tooltip } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import React, { useEffect, useState } from 'react';

import { type AiModelPricesResponse, aiBudgetsApi } from '../../../entity/aiUsage';
import { Card } from '../../../shared/ui/v2';
import { formatCount } from '../lib/format';
import { parsePrice } from '../lib/llmApps';
import { SuggestedPricesModal } from './SuggestedPricesModal';

interface Props {
  projectId: string;
  canManage: boolean;
}

interface PriceRow {
  key: string;
  /** Unset for a model seen without a price, or one being added. */
  id?: string;
  model: string;
  input: string;
  output: string;
  cached: string;
  cacheWrite: string;
  /** -1 unknown, null for a row being added. */
  seenCalls: number | null;
  isDirty: boolean;
}

const toText = (value: number | null) => (value === null ? '' : String(value));

const toRows = (response: AiModelPricesResponse): PriceRow[] => [
  ...response.prices.map((price) => ({
    key: price.id,
    id: price.id,
    model: price.model,
    input: toText(price.inputPerMillion),
    output: toText(price.outputPerMillion),
    cached: toText(price.cachedInputPerMillion),
    cacheWrite: toText(price.cacheWritePerMillion),
    seenCalls: price.seenCalls,
    isDirty: false,
  })),
  ...response.unpricedModels.map((seen) => ({
    key: `seen:${seen.model}`,
    model: seen.model,
    input: '',
    output: '',
    cached: '',
    cacheWrite: '',
    seenCalls: seen.calls,
    isDirty: false,
  })),
];

const seenText = (calls: number | null) => {
  if (calls === null) return '';
  if (calls < 0) return 'unknown';
  return calls > 0 ? `yes · ${formatCount(calls)} calls` : 'no';
};

export const ModelPricesComponent = ({ projectId, canManage }: Props): React.JSX.Element => {
  const { message } = App.useApp();

  const [rows, setRows] = useState<PriceRow[]>([]);
  const [seenError, setSeenError] = useState<string>();
  const [isLoading, setIsLoading] = useState(true);
  const [filledAsOf, setFilledAsOf] = useState<string | null>(null);
  const [isSuggestedOpen, setIsSuggestedOpen] = useState(false);
  const [savingKey, setSavingKey] = useState<string | null>(null);

  const load = async () => {
    try {
      const response = await aiBudgetsApi.listPrices(projectId);
      setRows(toRows(response));
      setSeenError(response.seenError);
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to load model prices');
    } finally {
      setIsLoading(false);
    }
  };

  const edit = (key: string, patch: Partial<PriceRow>) =>
    setRows((prev) =>
      prev.map((row) => (row.key === key ? { ...row, ...patch, isDirty: true } : row)),
    );

  const save = async (row: PriceRow) => {
    const input = parsePrice(row.input);
    const output = parsePrice(row.output);
    const cached = parsePrice(row.cached);
    const cacheWrite = parsePrice(row.cacheWrite);
    if (input === null || output === null || input === 'invalid' || output === 'invalid') {
      message.error('Set the input and output price (USD per million tokens)');
      return;
    }
    if (cached === 'invalid') {
      message.error('The cached input price must be a number, or empty to use the input price');
      return;
    }
    if (cacheWrite === 'invalid') {
      message.error('The cache write price must be a number, or empty to use the input price');
      return;
    }
    const request = {
      model: row.model.trim(),
      inputPerMillion: input,
      outputPerMillion: output,
      cachedInputPerMillion: cached,
      cacheWritePerMillion: cacheWrite,
    };
    setSavingKey(row.key);
    try {
      if (row.id) {
        await aiBudgetsApi.updatePrice(projectId, row.id, request);
      } else {
        await aiBudgetsApi.createPrice(projectId, request);
      }
      message.success(`Price for ${request.model} saved`);
      await load();
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to save the price');
    } finally {
      setSavingKey(null);
    }
  };

  const remove = async (row: PriceRow) => {
    if (!row.id) {
      setRows((prev) => prev.filter((r) => r.key !== row.key));
      return;
    }
    try {
      await aiBudgetsApi.deletePrice(projectId, row.id);
      message.success(`Price for ${row.model} deleted`);
      await load();
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to delete the price');
    }
  };

  const addRow = () =>
    setRows((prev) => [
      ...prev,
      {
        key: `new:${crypto.randomUUID()}`,
        model: '',
        input: '',
        output: '',
        cached: '',
        cacheWrite: '',
        seenCalls: null,
        isDirty: true,
      },
    ]);

  useEffect(() => {
    setIsLoading(true);
    void load();
  }, [projectId]);

  const priceInput = (
    row: PriceRow,
    field: 'input' | 'output' | 'cached' | 'cacheWrite',
    label: string,
  ) => (
    <Input
      size="small"
      className="!w-28 font-mono"
      aria-label={label}
      value={row[field]}
      placeholder={field === 'cached' || field === 'cacheWrite' ? 'as input' : 'not set'}
      disabled={!canManage}
      onChange={(e) => edit(row.key, { [field]: e.target.value })}
    />
  );

  const columns: ColumnsType<PriceRow> = [
    {
      title: 'Model (exact or prefix*)',
      key: 'model',
      render: (_, row) =>
        row.key.startsWith('new:') ? (
          <Input
            size="small"
            aria-label="Model"
            className="min-w-[180px] font-mono"
            placeholder="claude-sonnet-4-5*"
            value={row.model}
            onChange={(e) => edit(row.key, { model: e.target.value })}
          />
        ) : (
          <span className="font-mono text-xs">{row.model}</span>
        ),
    },
    { title: 'Input', key: 'input', render: (_, row) => priceInput(row, 'input', 'Input price') },
    {
      title: 'Output',
      key: 'output',
      render: (_, row) => priceInput(row, 'output', 'Output price'),
    },
    {
      title: 'Cached input',
      key: 'cached',
      render: (_, row) => priceInput(row, 'cached', 'Cached input price'),
    },
    {
      title: (
        <Tooltip title="Writing a prompt to the cache (Anthropic, Bedrock). Empty: billed as input.">
          Cache write
        </Tooltip>
      ),
      key: 'cacheWrite',
      render: (_, row) => priceInput(row, 'cacheWrite', 'Cache write price'),
    },
    {
      title: 'Seen in 24 h',
      key: 'seen',
      render: (_, row) => (
        <span
          className={
            row.seenCalls !== null && row.seenCalls > 0 && !row.id
              ? 'text-[var(--v2-orange)]'
              : 'text-gray-500 dark:text-gray-400'
          }
        >
          {seenText(row.seenCalls)}
        </span>
      ),
    },
    {
      title: '',
      key: 'actions',
      width: 90,
      render: (_, row) =>
        canManage && (
          <div className="flex gap-1">
            <Tooltip title="Save">
              <Button
                type="text"
                size="small"
                aria-label={`Save price for ${row.model || 'new model'}`}
                icon={<CheckOutlined />}
                disabled={!row.isDirty || !row.model.trim()}
                loading={savingKey === row.key}
                onClick={() => save(row)}
              />
            </Tooltip>
            {(row.id || row.key.startsWith('new:')) && (
              <Popconfirm
                title={row.id ? `Delete the price for ${row.model}?` : 'Remove this row?'}
                okText="Delete"
                okButtonProps={{ danger: true }}
                onConfirm={() => remove(row)}
              >
                <Tooltip title="Delete">
                  <Button
                    type="text"
                    size="small"
                    danger
                    aria-label={`Delete price for ${row.model || 'new model'}`}
                    icon={<DeleteOutlined />}
                  />
                </Tooltip>
              </Popconfirm>
            )}
          </div>
        ),
    },
  ];

  return (
    <Card
      title="Model prices"
      subtitle={
        <>
          USD per million tokens, for LLM apps&apos; cost estimates and budgets. Claude Code reports
          its own cost and doesn&apos;t use this table. Obzly doesn&apos;t fetch prices: check them
          against your provider.
        </>
      }
      extra={
        canManage && (
          <>
            <Button onClick={() => setIsSuggestedOpen(true)}>Suggested prices</Button>
            <Button type="primary" icon={<PlusOutlined />} onClick={addRow}>
              Add model
            </Button>
          </>
        )
      }
      bodyClassName="flex flex-col gap-3"
    >
      {filledAsOf && (
        <Alert
          type="warning"
          showIcon
          title={`Applied list prices dated ${filledAsOf}. Prices change and discounts differ: check them against your provider before relying on budgets.`}
        />
      )}
      {seenError && <Alert type="info" showIcon title={seenError} />}
      {isSuggestedOpen && (
        <SuggestedPricesModal
          projectId={projectId}
          onClose={() => setIsSuggestedOpen(false)}
          onApplied={(asOf) => {
            setIsSuggestedOpen(false);
            setFilledAsOf(asOf);
            void load();
          }}
        />
      )}
      {isLoading ? (
        <div className="flex justify-center p-8">
          <Spin indicator={<LoadingOutlined spin />} />
        </div>
      ) : (
        <Table<PriceRow>
          size="small"
          rowKey="key"
          columns={columns}
          dataSource={rows}
          pagination={false}
          scroll={{ x: 'max-content' }}
          locale={{ emptyText: 'No prices yet, and no LLM calls in the last 24 hours' }}
        />
      )}
    </Card>
  );
};
