import { DeleteOutlined, KeyOutlined, PlusOutlined } from '@ant-design/icons';
import { App, Button, Checkbox, Popconfirm, Table, Tag, Tooltip } from 'antd';
import { useState } from 'react';

import { APP_VERSION } from '../../../constants';
import {
  type Probe,
  type ProbeMember,
  type ProbeTokenResponse,
  syntheticsApi,
} from '../../../entity/synthetics';
import { lazyComponent } from '../../../shared/ui/lazyComponent';
import { Card } from '../../../shared/ui/v2';
import { browserState } from '../lib/probeInstall';
import { IconAction, StatusDot } from './parts';

// Loads when opened.
const ProbeWizard = lazyComponent(() => import('./ProbeWizard'), 'ProbeWizard', { fallback: null });

interface Props {
  probes: Probe[];
  canManage: boolean;
  onChanged: () => void;
}

const RECENT_STOP_MS = 10 * 60_000;

const releaseVersion = () => (APP_VERSION && /^\d/.test(APP_VERSION) ? APP_VERSION : '');

export const ProbesComponent = ({ probes, canManage, onChanged }: Props) => {
  const { message } = App.useApp();
  const [adding, setAdding] = useState(false);
  const [replaced, setReplaced] = useState<ProbeTokenResponse>();
  const [revokeOld, setRevokeOld] = useState(false);

  const rotate = async (probe: Probe) => {
    try {
      const response = await syntheticsApi.rotateProbeToken(probe.id, revokeOld);
      // The list knows the group's instances, and so its browsers.
      setReplaced({ ...response, probe });
      message.success(
        revokeOld
          ? `New token for ${probe.name}; the old one no longer works`
          : `New token for ${probe.name}; the old one keeps working for 24 h while you update its instances`,
      );
    } catch (reason) {
      message.error((reason as Error).message);
    }
  };

  const remove = async (probe: Probe) => {
    try {
      await syntheticsApi.deleteProbe(probe.id);
      message.success(`Probe group ${probe.name} deleted`);
      onChanged();
    } catch (reason) {
      message.error((reason as Error).message);
    }
  };

  return (
    <Card>
      <div className="mb-3 flex flex-wrap items-start justify-between gap-3">
        <p className="m-0 max-w-3xl text-sm text-gray-500 dark:text-gray-400">
          A probe group is one location with one token. Run as many instances with that token as you
          like: each monitor runs on one live instance, and moves to another within about a minute
          if it stops.
        </p>
        {canManage && (
          <Button type="primary" icon={<PlusOutlined />} onClick={() => setAdding(true)}>
            Add probe group
          </Button>
        )}
      </div>
      <Table<Probe>
        rowKey="id"
        size="middle"
        dataSource={probes}
        pagination={false}
        scroll={{ x: 900 }}
        expandable={{
          rowExpandable: (probe) => (probe.members ?? []).length > 0,
          expandedRowRender: (probe) => <Members members={probe.members ?? []} />,
        }}
        locale={{
          emptyText:
            'No probe groups yet. Add one, then install its instances where you want to test from.',
        }}
        columns={[
          {
            title: 'Status',
            key: 'online',
            width: 150,
            render: (_, probe) => {
              const members = probe.members ?? [];
              const live = members.filter((member) => member.live).length;
              if (members.length === 0) {
                return (
                  <span className="inline-flex items-center gap-2">
                    <StatusDot status={probe.online ? 'up' : 'down'} />
                    {probe.online ? 'Online' : 'Offline'}
                  </span>
                );
              }
              // Rollouts rename instances, so only a recent stop is a problem.
              const stopped = members.filter(
                (member) =>
                  !member.live && Date.now() - Date.parse(member.lastSeenAt) < RECENT_STOP_MS,
              ).length;
              return (
                <Tooltip
                  title={
                    stopped > 0
                      ? `${stopped} instance${stopped === 1 ? '' : 's'} stopped in the last 10 minutes; their monitors moved to the others`
                      : undefined
                  }
                >
                  <span className="inline-flex items-center gap-2">
                    <StatusDot status={live === 0 ? 'down' : stopped > 0 ? 'warn' : 'up'} />
                    {live === 0 ? 'No live instance' : `${live} live`}
                    {stopped > 0 && `, ${stopped} stopped`}
                  </span>
                </Tooltip>
              );
            },
          },
          {
            title: 'Location',
            dataIndex: 'location',
            render: (value: string) => <span className="font-mono text-xs">{value}</span>,
          },
          { title: 'Group', dataIndex: 'name' },
          {
            title: 'Browser',
            key: 'browser',
            render: (_, probe) => (
              <BrowserCell
                members={(probe.members ?? []).filter((member) => member.live)}
                none="Browser monitors don't run here: no live instance has a browser"
              />
            ),
          },
          {
            title: 'Version',
            dataIndex: 'version',
            render: (value: string) => (
              <span className="font-mono text-xs">
                {value || '—'}
                {value && releaseVersion() && value !== releaseVersion() && (
                  <Tag color="warning" className="ml-2">
                    update
                  </Tag>
                )}
              </span>
            ),
          },
          {
            title: 'Last seen',
            dataIndex: 'lastSeenAt',
            render: (value: string | null) => (value ? new Date(value).toLocaleString() : 'never'),
          },
          { title: 'Monitors', dataIndex: 'checks', align: 'right' },
          ...(canManage
            ? [
                {
                  title: 'Actions',
                  key: 'actions',
                  width: 90,
                  render: (_: unknown, probe: Probe) => (
                    <span className="inline-flex gap-0.5">
                      <Popconfirm
                        title={`Replace ${probe.name}'s token?`}
                        description={
                          <div className="max-w-xs">
                            <div>
                              Its running instances keep the old token for 24 h; update them to the
                              new one before then.
                            </div>
                            <Checkbox
                              className="mt-2"
                              checked={revokeOld}
                              onChange={(event) => setRevokeOld(event.target.checked)}
                            >
                              Revoke the old token now (it leaked)
                            </Checkbox>
                          </div>
                        }
                        okText="Replace"
                        onOpenChange={(open) => open && setRevokeOld(false)}
                        onConfirm={() => rotate(probe)}
                      >
                        <span>
                          <IconAction title="Replace token" icon={<KeyOutlined />} />
                        </span>
                      </Popconfirm>
                      <Popconfirm
                        title={`Delete probe group ${probe.name}?`}
                        description="Its instances stop running monitors."
                        okText="Delete"
                        okButtonProps={{ danger: true }}
                        onConfirm={() => remove(probe)}
                      >
                        <span>
                          <IconAction title="Delete" icon={<DeleteOutlined />} danger />
                        </span>
                      </Popconfirm>
                    </span>
                  ),
                },
              ]
            : []),
        ]}
      />

      {(adding || replaced) && (
        <ProbeWizard
          replaced={replaced}
          onChanged={onChanged}
          onClose={() => {
            setAdding(false);
            setReplaced(undefined);
          }}
        />
      )}
    </Card>
  );
};

/** A group's instances, newest heard first. */
const Members = ({ members }: { members: ProbeMember[] }) => (
  <Table<ProbeMember>
    rowKey="name"
    size="small"
    pagination={false}
    dataSource={[...members].sort((a, b) => b.lastSeenAt.localeCompare(a.lastSeenAt))}
    columns={[
      {
        title: 'Instance',
        dataIndex: 'name',
        render: (name: string, member) => (
          <span className="inline-flex items-center gap-2 font-mono text-xs">
            <StatusDot status={member.live ? 'up' : 'none'} size={8} />
            {name}
          </span>
        ),
      },
      {
        title: 'State',
        key: 'live',
        render: (_, member) => (member.live ? 'Live' : 'Gone (not heard from in a minute)'),
      },
      {
        title: 'Version',
        dataIndex: 'version',
        render: (value: string) => <span className="font-mono text-xs">{value || '—'}</span>,
      },
      {
        title: 'Browser',
        key: 'browser',
        render: (_, member) => <BrowserCell members={[member]} />,
      },
      { title: 'Monitors', dataIndex: 'checks', align: 'right' },
      {
        title: 'First seen',
        dataIndex: 'firstSeen',
        render: (value: string) => new Date(value).toLocaleString(),
      },
      {
        title: 'Last seen',
        dataIndex: 'lastSeenAt',
        render: (value: string) => new Date(value).toLocaleString(),
      },
    ]}
  />
);

/** Their browsers' versions, or why none works. */
const BrowserCell = ({ members, none }: { members: ProbeMember[]; none?: string }) => {
  const { state, title, detail } = browserState(members);
  return (
    <Tooltip title={detail ?? (state === 'none' ? none : undefined)}>
      <span
        className={
          state === 'problem'
            ? 'text-red-600 dark:text-red-400'
            : state === 'works'
              ? undefined
              : 'text-gray-500 dark:text-gray-400'
        }
      >
        {title}
        {state === 'works' && detail && (
          <Tag color="warning" className="ml-2">
            not everywhere
          </Tag>
        )}
      </span>
    </Tooltip>
  );
};
