import { PlusOutlined } from '@ant-design/icons';
import { Alert, Button, Table } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import type { JSX } from 'react';

import type { RumApp, RumAppsResponse } from '../../../entity/rum';
import { Card, ChangePill } from '../../../shared/ui/v2';
import { formatNumber } from '../lib/format';
import { joinSites } from '../lib/origins';
import type { SnippetTarget } from '../lib/snippet';
import { ago, appStatus } from '../lib/status';
import { InstallSnippet } from './InstallSnippet';
import { WebAppForm } from './WebAppForm';

const MAX_APPS = 20;

interface Props {
  projectId: string;
  data: RumAppsResponse;
  selected?: RumApp;
  isAdding: boolean;
  target: SnippetTarget;
  onSelect: (id: string) => void;
  onAdding: (adding: boolean) => void;
  onSaved: (app: RumApp) => void;
  onDeleted: () => void;
}

const COLUMNS: ColumnsType<RumApp> = [
  {
    title: 'Name',
    key: 'name',
    render: (_, app) => (
      // No handler of its own: the click bubbles to the row.
      <button
        type="button"
        className="cursor-pointer border-0 bg-transparent p-0 text-left font-mono text-[12.5px] [overflow-wrap:anywhere] text-[var(--v2-accent)]"
      >
        {app.name}
      </button>
    ),
  },
  {
    title: 'Allowed sites',
    key: 'sites',
    render: (_, app) => (
      <span className="[overflow-wrap:anywhere]">{joinSites(app.allowedOrigins)}</span>
    ),
  },
  { title: 'Sessions kept', key: 'rate', align: 'right', render: (_, app) => `${app.sampleRate}%` },
  {
    title: 'Last event',
    key: 'last',
    render: (_, app) => (
      <>
        <span className="whitespace-nowrap">{ago(app.lastEventAt)}</span>
        <span className="block text-xs whitespace-nowrap text-gray-500 dark:text-gray-400">
          {formatNumber(app.eventsToday)} today
          {app.refusedToday > 0 && `, ${formatNumber(app.refusedToday)} refused`}
        </span>
      </>
    ),
  },
  {
    title: 'Status',
    key: 'status',
    render: (_, app) => {
      const status = appStatus(app, Date.now());
      return <ChangePill text={status.label} tone={status.tone} />;
    },
  },
];

export const WebAppsSection = ({
  projectId,
  data,
  selected,
  isAdding,
  target,
  onSelect,
  onAdding,
  onSaved,
  onDeleted,
}: Props): JSX.Element => {
  const { apps, canManage, clientIpWarning } = data;
  const isFull = apps.length >= MAX_APPS;
  return (
    <>
      {clientIpWarning && (
        <Alert
          type="warning"
          showIcon
          title="Every visitor may look like one address"
          description={clientIpWarning}
        />
      )}
      <Card
        title="Web apps"
        subtitle="One per website. Only project admins can add or change them."
        extra={
          canManage && (
            <Button
              type="primary"
              icon={<PlusOutlined />}
              disabled={isAdding || isFull}
              title={isFull ? `A project can have ${MAX_APPS} web apps` : undefined}
              onClick={() => onAdding(true)}
            >
              Add web app
            </Button>
          )
        }
      >
        <Table<RumApp>
          rowKey="id"
          size="small"
          columns={COLUMNS}
          dataSource={apps}
          pagination={false}
          scroll={{ x: 720 }}
          locale={{ emptyText: 'No web apps yet' }}
          onRow={(app) => ({ onClick: () => onSelect(app.id), className: 'cursor-pointer' })}
          rowClassName={(app) =>
            !isAdding && app.id === selected?.id ? 'bg-[var(--v2-ok-soft)]' : ''
          }
        />
      </Card>

      {isAdding ? (
        <WebAppForm
          key="new"
          projectId={projectId}
          canManage={canManage}
          onSaved={onSaved}
          onDeleted={onDeleted}
          onCancel={() => onAdding(false)}
        />
      ) : (
        selected && (
          <>
            <WebAppForm
              key={selected.id}
              projectId={projectId}
              app={selected}
              canManage={canManage}
              onSaved={onSaved}
              onDeleted={onDeleted}
              onCancel={() => undefined}
            />
            <InstallSnippet app={selected} target={target} />
          </>
        )
      )}
    </>
  );
};
