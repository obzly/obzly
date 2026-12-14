// Obzly's own checks, per deployment. A Site that doesn't answer shows as such instead of
// failing the page.
import { LoadingOutlined } from '@ant-design/icons';
import { App, Button, Select, Spin, Table, Tooltip } from 'antd';
import dayjs from 'dayjs';
import { useCallback, useEffect, useRef, useState } from 'react';

import { IS_CONTROL_PLANE } from '../../../constants';
import { type SiteAdmin, sitesApi } from '../../../entity/sites';
import {
  type HealthAlertMode,
  type HealthAlertSettings,
  type HealthCheck,
  type HealthReplica,
  type SiteHealth,
  type UpgradeStatusScope,
  systemApi,
} from '../../../entity/system';
import { useVisibleInterval } from '../../../shared/lib';
import { Card } from '../../../shared/ui/v2';
import {
  CHECK_PILL,
  formatShare,
  healthAlertsNote,
  healthSummary,
  recentCrashes,
  sortChecks,
} from '../lib/health';

interface Props {
  /** Scrolls to and opens this Site. */
  focusSiteId?: string;
}

interface Deployment {
  scope: UpgradeStatusScope;
  name: string;
  siteId?: string;
  health?: SiteHealth;
  error?: string;
}

const REFRESH_MS = 30_000;
const PILL = 'inline-flex shrink-0 items-center gap-1 rounded-full px-2 py-0.5 text-xs font-medium';
const UNREACHABLE = { label: "Can't check", cls: 'bg-red-500/15 text-[var(--v2-red)]' };

const ALERT_MODES: { value: HealthAlertMode; label: string }[] = [
  { value: 'all', label: 'Every channel open to all projects' },
  { value: 'custom', label: 'Chosen channels' },
  { value: 'none', label: 'No channel' },
];

const CheckRow = ({ check }: { check: HealthCheck }) => (
  <div className="grid grid-cols-[minmax(120px,200px)_minmax(0,1fr)_auto] items-start gap-3.5 border-t border-gray-200 py-2.5 dark:border-gray-700">
    <b className="text-sm font-medium text-gray-900 dark:text-gray-50">{check.title}</b>
    <span className="min-w-0 text-[13px] break-words text-gray-600 dark:text-gray-300">
      {check.detail}
      {check.hint && (
        <span className="mt-0.5 block text-gray-500 dark:text-gray-400">{check.hint}</span>
      )}
      {check.quiet && (
        <span className="mt-0.5 block text-gray-500 dark:text-gray-400">
          Not alerting: only problems that last or keep happening do.
        </span>
      )}
    </span>
    <span className={`${PILL} ${CHECK_PILL[check.status].cls}`}>
      {CHECK_PILL[check.status].label}
    </span>
  </div>
);

const ReplicasTable = ({ replicas }: { replicas: HealthReplica[] }) => (
  <Table<HealthReplica>
    rowKey={(replica) => `${replica.instance}/${replica.serviceMode}`}
    size="small"
    dataSource={replicas}
    pagination={false}
    scroll={{ x: 720 }}
    columns={[
      {
        title: 'Replica',
        dataIndex: 'instance',
        render: (instance: string) => <span className="font-mono text-xs">{instance}</span>,
      },
      { title: 'Runs as', dataIndex: 'serviceMode', width: 120 },
      {
        title: 'Version',
        dataIndex: 'version',
        width: 100,
        render: (version: string) => <span className="font-mono text-xs">{version}</span>,
      },
      {
        title: 'Up for',
        dataIndex: 'startedAt',
        width: 120,
        render: (at: string) => dayjs(at).fromNow(true),
      },
      {
        title: 'Memory',
        key: 'memory',
        width: 90,
        render: (_, { stats }) => formatShare(stats.memoryUsedBytes, stats.memoryLimitBytes),
      },
      {
        title: 'Disk',
        key: 'disk',
        width: 80,
        render: (_, { stats }) => formatShare(stats.diskUsedBytes, stats.diskTotalBytes),
      },
      {
        title: <Tooltip title="Killed or crashed in the last 24 hours">Killed, 24 h</Tooltip>,
        key: 'crashes',
        width: 110,
        render: (_, replica) => {
          const crashes = recentCrashes(replica);
          return crashes.length === 0 ? (
            0
          ) : (
            <Tooltip title={`Last ${dayjs(crashes[crashes.length - 1]).fromNow()}`}>
              <b className="text-[var(--v2-orange)]">{crashes.length}</b>
            </Tooltip>
          );
        },
      },
      {
        title: 'Reported',
        dataIndex: 'reportedAt',
        width: 130,
        render: (at: string) => dayjs(at).fromNow(),
      },
    ]}
  />
);

const AlertChannels = ({
  scope,
  alerts,
  onSaved,
}: {
  scope: UpgradeStatusScope;
  alerts: HealthAlertSettings;
  onSaved: (alerts: HealthAlertSettings) => void;
}) => {
  const { message } = App.useApp();
  // Chosen channels are saved once at least one is picked.
  const [mode, setMode] = useState(alerts.mode);
  const [isSaving, setIsSaving] = useState(false);

  const save = async (next: HealthAlertMode, channelIds: string[]) => {
    setMode(next);
    if (next === 'custom' && channelIds.length === 0) return;
    setIsSaving(true);
    try {
      onSaved(await systemApi.saveHealthAlerts(scope, next, channelIds));
      message.success('Health alert channels saved');
    } catch (error) {
      setMode(alerts.mode);
      message.error((error as Error).message);
    } finally {
      setIsSaving(false);
    }
  };

  // One turned off after it was chosen isn't shown as chosen; saving it again is refused.
  const isOff = (id: string) =>
    alerts.channels.some((channel) => channel.id === id && channel.healthAlerts === false);
  const none = alerts.channels.every((channel) => channel.healthAlerts === false);
  return (
    <div className="flex flex-col gap-2 border-t border-gray-200 pt-3 dark:border-gray-700">
      <div className="flex flex-wrap items-center gap-2 text-sm">
        <span className="text-gray-700 dark:text-gray-200">
          When a check fails for 5 minutes, notify
        </span>
        <Select
          value={mode}
          onChange={(next) => void save(next, alerts.channelIds)}
          options={ALERT_MODES.map((option) => ({
            ...option,
            disabled: none && option.value === 'custom',
          }))}
          loading={isSaving}
          disabled={isSaving}
          style={{ width: 270 }}
          aria-label="Which channels health alerts go to"
        />
        {mode === 'custom' && (
          <Select
            mode="multiple"
            value={alerts.mode === 'custom' ? alerts.channelIds.filter((id) => !isOff(id)) : []}
            onChange={(channelIds) => void save('custom', channelIds)}
            options={alerts.channels.map((c) => ({
              value: c.id,
              label: `${c.name} (${c.healthAlerts === false ? 'health alerts off' : c.kind})`,
              disabled: c.healthAlerts === false,
            }))}
            placeholder="Pick at least one"
            disabled={isSaving}
            style={{ minWidth: 240 }}
            aria-label="Health alert channels"
          />
        )}
      </div>
      <p className="m-0 text-xs text-gray-500 dark:text-gray-400">
        {healthAlertsNote({ ...alerts, mode })}
      </p>
    </div>
  );
};

const DeploymentCard = ({
  deployment,
  startOpen,
  onAlertsSaved,
}: {
  deployment: Deployment;
  startOpen: boolean;
  onAlertsSaved: (alerts: HealthAlertSettings) => void;
}) => {
  const [isOpen, setIsOpen] = useState(startOpen);
  const { health, error } = deployment;
  const pill = health ? CHECK_PILL[health.status] : UNREACHABLE;
  const checks = sortChecks(health?.checks ?? []);
  const shown = isOpen ? checks : checks.filter((check) => check.status !== 'ok');

  return (
    <Card
      title={deployment.name}
      subtitle={health ? healthSummary(health) : `Couldn't read its health: ${error}`}
      extra={
        <span className="flex items-center gap-2">
          {health && (
            <Button size="small" type="text" onClick={() => setIsOpen(!isOpen)}>
              {isOpen ? 'Show problems only' : 'Show everything'}
            </Button>
          )}
          <span className={`${PILL} ${pill.cls}`}>{pill.label}</span>
        </span>
      }
      bodyClassName="flex flex-col gap-3"
    >
      {shown.length > 0 && (
        <div>
          {shown.map((check) => (
            <CheckRow key={check.id} check={check} />
          ))}
        </div>
      )}
      {health && isOpen && <ReplicasTable replicas={health.replicas} />}
      {health?.alerts && isOpen && (
        <AlertChannels scope={deployment.scope} alerts={health.alerts} onSaved={onAlertsSaved} />
      )}
    </Card>
  );
};

export const HealthComponent = ({ focusSiteId }: Props) => {
  const [deployments, setDeployments] = useState<Deployment[]>();
  const [isLoading, setIsLoading] = useState(false);
  const focused = useRef<HTMLDivElement>(null);

  const load = useCallback(async () => {
    setIsLoading(true);
    const list: Deployment[] = IS_CONTROL_PLANE
      ? [
          ...(await sitesApi.listSitesAdmin().catch(() => [] as SiteAdmin[]))
            .filter((site) => site.enabled)
            .map((site): Deployment => ({
              scope: `site:${site.id}`,
              name: site.displayName || site.id,
              siteId: site.id,
            })),
          { scope: 'central', name: 'Control plane' },
        ]
      : [{ scope: 'site', name: 'This deployment' }];
    setDeployments(
      await Promise.all(
        list.map(async (item) => {
          try {
            return { ...item, health: await systemApi.getHealth(item.scope) };
          } catch (error) {
            return { ...item, error: (error as Error).message };
          }
        }),
      ),
    );
    setIsLoading(false);
  }, []);

  useEffect(() => {
    void load();
  }, [load]);
  useVisibleInterval(() => void load(), REFRESH_MS);

  const isLoaded = !!deployments;
  useEffect(() => {
    focused.current?.scrollIntoView({ block: 'start' });
  }, [isLoaded]);

  if (!deployments) {
    return (
      <div className="flex justify-center py-16">
        <Spin indicator={<LoadingOutlined spin />} />
      </div>
    );
  }

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="m-0 text-sm text-gray-500 dark:text-gray-400">
          {IS_CONTROL_PLANE
            ? "Obzly's own checks on every Site and this control plane"
            : "Obzly's own checks on this deployment"}
        </p>
        <Button size="small" loading={isLoading} onClick={() => void load()}>
          Check again
        </Button>
      </div>
      {deployments.map((item) => (
        <div
          key={item.scope}
          ref={item.siteId && item.siteId === focusSiteId ? focused : undefined}
        >
          <DeploymentCard
            deployment={item}
            startOpen={!IS_CONTROL_PLANE || (!!item.siteId && item.siteId === focusSiteId)}
            onAlertsSaved={(alerts) =>
              setDeployments((current) =>
                current?.map((other) =>
                  other.scope === item.scope && other.health
                    ? { ...other, health: { ...other.health, alerts } }
                    : other,
                ),
              )
            }
          />
        </div>
      ))}
    </div>
  );
};
