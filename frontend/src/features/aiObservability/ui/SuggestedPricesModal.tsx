import { LoadingOutlined } from '@ant-design/icons';
import { Alert, App, Modal, Spin, Table, Tag } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import React, { useEffect, useState } from 'react';

import {
  type AiModelPriceRequest,
  type SuggestedPrice,
  aiBudgetsApi,
} from '../../../entity/aiUsage';

interface Props {
  projectId: string;
  onClose: () => void;
  onApplied: (asOf: string) => void;
}

const STATUS_TAG: Record<SuggestedPrice['status'], { color: string; label: string }> = {
  missing: { color: 'blue', label: 'No price yet' },
  different: { color: 'orange', label: 'Yours differs' },
  same: { color: 'default', label: 'Same' },
};

const priceText = (value: number | null | undefined) =>
  value === null || value === undefined ? '-' : `$${value}`;

const priceCell = (suggested: number | null, current?: number | null) => {
  if (current === undefined || current === suggested) return priceText(suggested);
  return (
    <span>
      {priceText(suggested)}{' '}
      <span className="text-xs text-gray-500 line-through dark:text-gray-400">
        {priceText(current)}
      </span>
    </span>
  );
};

/** Pick list prices to add or update; nothing changes until Apply. */
export const SuggestedPricesModal = ({
  projectId,
  onClose,
  onApplied,
}: Props): React.JSX.Element => {
  const { message } = App.useApp();

  const [prices, setPrices] = useState<SuggestedPrice[]>([]);
  const [asOf, setAsOf] = useState('');
  const [selected, setSelected] = useState<React.Key[]>([]);
  const [isLoading, setIsLoading] = useState(true);
  const [isApplying, setIsApplying] = useState(false);

  const load = async () => {
    try {
      const response = await aiBudgetsApi.getSuggestedPrices(projectId);
      setPrices(response.prices);
      setAsOf(response.asOf);
      setSelected(response.prices.filter((p) => p.status === 'missing').map((p) => p.model));
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to load suggested prices');
    } finally {
      setIsLoading(false);
    }
  };

  const apply = async () => {
    setIsApplying(true);
    try {
      const response = await aiBudgetsApi.fillCommonPrices(projectId, {
        models: selected.map(String),
        update: true,
      });
      const parts = [
        response.added && `added ${response.added}`,
        response.updated && `updated ${response.updated}`,
      ].filter(Boolean);
      message.success(parts.length ? `Prices ${parts.join(', ')}` : 'Nothing to change');
      onApplied(response.asOf);
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to apply prices');
    } finally {
      setIsApplying(false);
    }
  };

  useEffect(() => {
    void load();
  }, [projectId]);

  const current = (row: SuggestedPrice, field: keyof AiModelPriceRequest) =>
    row.current ? (row.current[field] as number | null) : undefined;

  const columns: ColumnsType<SuggestedPrice> = [
    {
      title: 'Model',
      key: 'model',
      render: (_, row) => <span className="font-mono text-xs">{row.model}</span>,
    },
    {
      title: 'Input',
      key: 'input',
      render: (_, row) => priceCell(row.inputPerMillion, current(row, 'inputPerMillion')),
    },
    {
      title: 'Output',
      key: 'output',
      render: (_, row) => priceCell(row.outputPerMillion, current(row, 'outputPerMillion')),
    },
    {
      title: 'Cached input',
      key: 'cached',
      render: (_, row) =>
        priceCell(row.cachedInputPerMillion, current(row, 'cachedInputPerMillion')),
    },
    {
      title: 'Cache write',
      key: 'cacheWrite',
      render: (_, row) => priceCell(row.cacheWritePerMillion, current(row, 'cacheWritePerMillion')),
    },
    {
      title: '',
      key: 'status',
      render: (_, row) => (
        <Tag color={STATUS_TAG[row.status].color}>{STATUS_TAG[row.status].label}</Tag>
      ),
    },
  ];

  return (
    <Modal
      open
      title="Suggested prices"
      width={900}
      okText={`Apply ${selected.length} ${selected.length === 1 ? 'price' : 'prices'}`}
      okButtonProps={{ disabled: selected.length === 0, loading: isApplying }}
      onOk={apply}
      onCancel={onClose}
    >
      <div className="flex flex-col gap-3">
        <Alert
          type="info"
          showIcon
          title={`Public list prices as of ${asOf || '...'}, USD per million tokens. Your contract may differ; models without a price yet are selected.`}
        />
        {isLoading ? (
          <div className="flex justify-center p-8">
            <Spin indicator={<LoadingOutlined spin />} />
          </div>
        ) : (
          <Table<SuggestedPrice>
            size="small"
            rowKey="model"
            columns={columns}
            dataSource={prices}
            pagination={false}
            scroll={{ x: 'max-content', y: 420 }}
            rowSelection={{
              selectedRowKeys: selected,
              onChange: setSelected,
              getCheckboxProps: (row) => ({ disabled: row.status === 'same' }),
            }}
          />
        )}
      </div>
    </Modal>
  );
};
