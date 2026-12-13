export type CheckStatus = 'ok' | 'warning' | 'critical';

export interface HealthCheck {
  id: string;
  title: string;
  status: CheckStatus;
  detail: string;
  /** What to do about it; absent when ok. */
  hint?: string;
}

export interface HealthReplica {
  instance: string;
  serviceMode: string;
  version: string;
  startedAt: string;
  reportedAt: string;
  /** When earlier runs of this replica were killed, over the last day. */
  crashes: string[] | null;
  stats: {
    diskUsedBytes: number;
    diskTotalBytes: number;
    memoryUsedBytes: number;
    /** 0: no limit. */
    memoryLimitBytes: number;
  };
}

/** all: every channel open to all projects, later ones included. */
export type HealthAlertMode = 'all' | 'custom' | 'none';

export interface HealthAlertSettings {
  mode: HealthAlertMode;
  channelIds: string[];
  channels: { id: string; name: string; kind: string }[];
}

export interface SiteHealth {
  status: CheckStatus;
  serviceMode: string;
  version: string;
  checkedAt: string;
  checks: HealthCheck[];
  replicas: HealthReplica[];
  /** Absent on a control plane. */
  alerts?: HealthAlertSettings;
}
