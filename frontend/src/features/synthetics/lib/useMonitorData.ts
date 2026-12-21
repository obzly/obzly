import { useEffect, useRef, useState } from 'react';

import {
  type CheckView,
  type MaintenanceOccurrence,
  syntheticsApi,
} from '../../../entity/synthetics';
import { type MonitorDataCaches, type Query, loadMonitorData } from './monitorDataLoader';
import { rangeCache } from './rangeCache';
import type { MonitorState, MonitorStatus } from './status';
import type { SlotStatus } from './strip';

export type RangeKey = '1h' | '24h' | '7d';

export const RANGE_SECONDS: Record<RangeKey, number> = {
  '1h': 3600,
  '24h': 86400,
  '7d': 7 * 86400,
};

export { STRIP_SLOTS, type SlotStatus, locationStrip, monitorStrip, stripWindow } from './strip';

export interface MonitorData {
  state: MonitorState;
  /** Share of runs that passed over the range, 0..1. */
  uptime?: number;
  p95Ms?: number;
  /** The p95 loads after the rest: still on its way, or its query failed. */
  p95State?: 'loading' | 'failed';
  certDays?: number;
  strip: SlotStatus[];
  /** Down parents that make this monitor Impacted. */
  impactedBy?: CheckView[];
  maintenance?: MonitorMaintenance;
}

/** A monitor's maintenance: now, within the hour, and the time it takes out of the range. */
export interface MonitorMaintenance {
  active?: MaintenanceOccurrence;
  upcoming?: MaintenanceOccurrence;
  excludedMs: number;
}

/** How many monitors had each status one range before now, for change pills. */
export interface PreviousCounts {
  /** How long ago: the range's length. */
  seconds: number;
  counts: Partial<Record<MonitorStatus, number>>;
}

export interface MonitorDataResult {
  data: Map<string, MonitorData>;
  /** Unknown when a destination's results couldn't be read. */
  previous?: PreviousCounts;
  /** Destinations whose results couldn't be read ("site/project": reason). */
  errors: string[];
  loading: boolean;
  /** Some monitor's p95 is still on its way. */
  p95Loading?: boolean;
  from: number;
  to: number;
  stepSeconds: number;
}

const NO_MAINTENANCE: MaintenanceOccurrence[] = [];
const MAX_SERIES = 10000;

/**
 * Status, uptime, p95, certificate days and availability strips for every
 * monitor, queried once per destination (loadMonitorData). Maintenance turns
 * red and amber into Maintenance, hatches its slots and leaves its time out
 * of uptime. Everything but the p95 shows at once; each destination's p95
 * when it arrives. Status and strips load on every refresh; uptime, p95 and
 * certificates at most every 5 minutes. Nothing loads while disabled.
 */
export const useMonitorData = (
  checks: CheckView[],
  range: RangeKey,
  refresh: number,
  maintenance: MaintenanceOccurrence[] = NO_MAINTENANCE,
  enabled = true,
): MonitorDataResult => {
  const [result, setResult] = useState<MonitorDataResult>(() => ({
    data: new Map(),
    errors: [],
    loading: true,
    from: 0,
    to: 0,
    stepSeconds: 0,
  }));
  const [caches] = useState((): MonitorDataCaches => ({
    values: rangeCache(),
    p95: rangeCache(),
    previous: rangeCache(),
  }));
  // What the shown result was loaded for: coming back to a view reloads
  // only when something changed, or its p95 hadn't arrived.
  const loaded = useRef<{
    checks: CheckView[];
    range: RangeKey;
    refresh: number;
    maintenance: MaintenanceOccurrence[];
    complete: boolean;
  }>(undefined);

  useEffect(() => {
    if (!enabled) return;
    const last = loaded.current;
    if (
      last?.complete &&
      last.checks === checks &&
      last.range === range &&
      last.refresh === refresh &&
      last.maintenance === maintenance
    ) {
      return;
    }
    const controller = new AbortController();
    // A new range shows the spinner; a refresh swaps the numbers in quietly.
    if (last?.range !== range) {
      setResult((previous) => (previous.loading ? previous : { ...previous, loading: true }));
    }
    void loadMonitorData(
      {
        checks,
        seconds: RANGE_SECONDS[range],
        maintenance,
        queriesFor: (siteId, projectId) => queriesFor(siteId, projectId, controller.signal),
        caches,
        signal: controller.signal,
        keepP95: last?.range === range,
        onShown: () => {
          loaded.current = { checks, range, refresh, maintenance, complete: false };
        },
      },
      setResult,
    ).then(() => {
      if (!controller.signal.aborted && loaded.current) loaded.current.complete = true;
    });
    return () => controller.abort();
  }, [checks, range, refresh, maintenance, enabled, caches]);

  return result;
};

const queriesFor = (siteId: string, projectId: string, signal: AbortSignal): Query => ({
  instant: (query, { at, alignSeconds } = {}) =>
    syntheticsApi.promql(
      siteId,
      projectId,
      {
        query,
        instant: true,
        maxSeries: MAX_SERIES,
        ...(at === undefined ? {} : { end: new Date(at).toISOString() }),
        ...(alignSeconds === undefined ? {} : { alignSeconds }),
      },
      signal,
    ),
  ranged: (query, from, to, step) =>
    syntheticsApi.promql(
      siteId,
      projectId,
      {
        query,
        start: new Date(from).toISOString(),
        end: new Date(to).toISOString(),
        stepSeconds: step,
        maxSeries: MAX_SERIES,
      },
      signal,
    ),
});
