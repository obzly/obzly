import type {
  CheckView,
  MaintenanceOccurrence,
  PromQLResponse,
  PromQLSeries,
} from '../../../entity/synthetics';
import { queryInChunks } from './chunks';
import {
  type Interval,
  activeFor,
  coveredMs,
  intervalsFor,
  markMaintenance,
  occurrencesByMonitor,
  upcomingFor,
  uptimeExcluding,
  withMaintenance,
} from './maintenance';
import { reuseUnchanged } from './monitorData';
import {
  groupBy,
  idsMatcher,
  indexBy,
  latestBy,
  mergedQuantile,
  passRatio,
  quantileResolution,
  selector,
  statusWindow,
} from './queries';
import type { RangeCache } from './rangeCache';
import {
  type MonitorStatus,
  byDestination,
  downThreshold,
  impactedBy,
  monitorState,
} from './status';
import { STRIP_SLOTS, monitorStrip, stripWindow } from './strip';
import type { MonitorData, MonitorDataResult, PreviousCounts } from './useMonitorData';

/** PromQL against one destination. */
export interface Query {
  /** Evaluated now, or at `at` (Unix ms); `alignSeconds` lets the Site share it (see rangeAlign). */
  instant: (
    query: string,
    options?: { at?: number; alignSeconds?: number },
  ) => Promise<PromQLResponse>;
  ranged: (query: string, from: number, to: number, step: number) => Promise<PromQLResponse>;
}

/** Uptime and certificate days over the whole range, per monitor ID. */
export interface RangeValues {
  uptime: Map<string, number | undefined>;
  cert: Map<string, number>;
}

export interface PreviousStatus {
  up: Map<string, PromQLSeries[]>;
  warn: Map<string, PromQLSeries[]>;
}

export interface MonitorDataCaches {
  values: RangeCache<RangeValues>;
  /** p95 per monitor ID, in seconds. */
  p95: RangeCache<Map<string, number>>;
  previous: RangeCache<PreviousStatus>;
}

export interface MonitorDataRequest {
  checks: CheckView[];
  seconds: number;
  maintenance: MaintenanceOccurrence[];
  queriesFor: (siteId: string, projectId: string) => Query;
  caches: MonitorDataCaches;
  signal: AbortSignal;
  /** A refresh of the shown range: a monitor keeps its p95 until the new one arrives. */
  keepP95: boolean;
  /** Called once everything but the p95 is shown. */
  onShown?: () => void;
  now?: number;
}

/** Applies a change to the shown result (setState's updater form). */
export type MonitorDataUpdate = (next: (current: MonitorDataResult) => MonitorDataResult) => void;

const NO_MAINTENANCE: MaintenanceOccurrence[] = [];
const NO_SERIES: PromQLSeries[] = [];
const EMPTY: PromQLResponse = { resultType: 'matrix', series: [] };
// Uptime that leaves maintenance out counts runs per step of range/1440, so
// the edges of a window are off by at most a minute in a day.
const UPTIME_POINTS = 1440;
const CERT_WINDOW = '2h';

/**
 * How far the Site may round the end of a range value down (and share it
 * across viewers and replicas until the next multiple): a minute in an hour,
 * 5 minutes from a day up, as long as the values are kept here anyway.
 */
export const rangeAlign = (seconds: number): number => (seconds >= 86400 ? 300 : 60);

/**
 * Loads status, strips, uptime and certificate days for every monitor and
 * shows them at once (update), then each destination's p95 when it arrives:
 * the p95 is the slow query over a week, and nothing else waits for it. A
 * monitor's p95 is 'loading' until then ('failed' if its query fails, which
 * leaves the rest alone); a refresh of the same range keeps the shown p95
 * meanwhile.
 */
export const loadMonitorData = async (
  request: MonitorDataRequest,
  update: MonitorDataUpdate,
): Promise<void> => {
  const { checks, seconds, maintenance, queriesFor, caches, signal, keepP95 } = request;
  const { from, to, step } = stripWindow(seconds, request.now);
  const previousAt = to - seconds * 1000;
  const uptimeStep = Math.max(60, Math.round(seconds / UPTIME_POINTS));
  const align = rangeAlign(seconds);

  const data = new Map<string, MonitorData>();
  const errors: string[] = [];
  // Each monitor's own status one range ago, judged like the current one.
  const previousOwn = new Map<string, MonitorStatus>();
  let previousKnown = true;
  const byMonitor = occurrencesByMonitor(maintenance);
  const intervals = new Map<string, Interval[]>();
  for (const check of checks) {
    const found = intervalsFor(check.id, byMonitor.get(check.id) ?? NO_MAINTENANCE, from, to);
    if (found.length > 0) intervals.set(check.id, found);
  }
  for (const check of checks) {
    if (!check.enabled) {
      data.set(check.id, {
        state: monitorState(check, [], []),
        strip: Array(STRIP_SLOTS).fill('none'),
      });
    }
  }
  // p95 per destination: started with the rest, shown when it arrives.
  const p95Loads: { ids: string[]; load: Promise<Map<string, number>> }[] = [];
  // Undefined for a monitor without timings.
  const p95Arrived = new Map<string, number | undefined>();
  const p95Failed = new Set<string>();

  await Promise.all(
    [...byDestination(checks.filter((check) => check.enabled))].map(async ([key, group]) => {
      const { siteId, projectId } = group[0].destination;
      const query = queriesFor(siteId, projectId);
      const inMaintenance = group.filter((check) => intervals.has(check.id));
      const monitorsKey = [
        seconds,
        key,
        group.map((check) => `${check.id}:${check.intervalSeconds}`).join(','),
      ].join('|');
      const rangeKey = [
        monitorsKey,
        inMaintenance
          .map(
            (check) =>
              `${check.id}:${(intervals.get(check.id) ?? []).map((item) => `${item.start}-${item.end}`).join(';')}`,
          )
          .join(','),
      ].join('|');
      const ids = group.map((check) => check.id);
      // Maintenance doesn't change a p95: its key leaves it out.
      const p95 = caches.p95.load(monitorsKey, () => p95Values(group, query, seconds, align));
      p95Loads.push({ ids, load: p95 });
      p95.then(
        (values) => ids.forEach((id) => p95Arrived.set(id, values.get(id))),
        () => ids.forEach((id) => p95Failed.add(id)),
      );
      try {
        const [latest, strips, values, before] = await Promise.all([
          latestStatus(group, query),
          queryInChunks(group, (chunk) => {
            const only = idsMatcher(chunk, group.length);
            const perLocation = `min by (check_id, location) (min_over_time(${selector('synthetics_up', only)}[${step}s]))`;
            return Promise.all([
              query.ranged(`sum by (check_id) (${perLocation} == bool 0)`, from, to, step),
              query.ranged(`count by (check_id) (${perLocation})`, from, to, step),
              query.ranged(
                `max by (check_id) (max_over_time(${selector('synthetics_warn', only)}[${step}s]))`,
                from,
                to,
                step,
              ),
            ]);
          }),
          caches.values.load(rangeKey, () =>
            rangeValues(group, inMaintenance, intervals, query, {
              seconds,
              from,
              to,
              uptimeStep,
              align,
            }),
          ),
          // Barely moves in a few minutes: cached like the range values.
          caches.previous
            .load(rangeKey, () => latestStatus(group, query, previousAt))
            .catch(() => undefined),
        ]);
        if (!before) previousKnown = false;
        const [failing, reporting, warned] = strips.map((item) => indexBy(item.series, 'check_id'));
        for (const check of group) {
          if (before) {
            previousOwn.set(
              check.id,
              monitorState(
                check,
                before.up.get(check.id) ?? NO_SERIES,
                before.warn.get(check.id) ?? NO_SERIES,
              ).status,
            );
          }
          const points = (index: Map<string, PromQLSeries[]>) => index.get(check.id)?.[0]?.points;
          data.set(check.id, {
            state: monitorState(
              check,
              latest.up.get(check.id) ?? NO_SERIES,
              latest.warn.get(check.id) ?? NO_SERIES,
            ),
            uptime: values.uptime.get(check.id),
            certDays: scaled(values.cert.get(check.id), 1 / 86400),
            strip: markMaintenance(
              monitorStrip(
                points(failing),
                points(reporting),
                points(warned),
                from,
                step,
                (locations) => downThreshold(check, locations),
                check.intervalSeconds,
              ),
              from,
              step,
              intervals.get(check.id) ?? [],
            ),
          });
        }
      } catch (error) {
        if (signal.aborted) return;
        previousKnown = false;
        errors.push(`${key}: ${(error as Error).message}`);
        for (const check of group) {
          data.set(check.id, {
            state: monitorState(check, [], []),
            strip: Array(STRIP_SLOTS).fill('none'),
          });
        }
      }
    }),
  );
  const ownStatus = (check: CheckView) => data.get(check.id)?.state.status ?? 'none';
  for (const [id, parents] of impactedBy(checks, ownStatus)) {
    const item = data.get(id);
    if (item)
      data.set(id, {
        ...item,
        state: { ...item.state, status: 'impacted' },
        impactedBy: parents,
      });
  }
  // After Impacted, which judges parents on their own results: a
  // child of a parent in maintenance still shows Impacted.
  const now = Date.now();
  for (const check of checks) {
    const item = data.get(check.id);
    const own = byMonitor.get(check.id);
    if (!item || !own) continue;
    const active = activeFor(check.id, own, now);
    const upcoming = upcomingFor(check.id, own, now);
    if (!active && !upcoming && !intervals.has(check.id)) continue;
    data.set(check.id, {
      ...item,
      state: { ...item.state, status: withMaintenance(item.state.status, !!active) },
      maintenance: {
        active,
        upcoming,
        excludedMs: coveredMs(intervals.get(check.id) ?? [], from, to),
      },
    });
  }
  const previous = previousKnown
    ? previousCounts(checks, previousOwn, byMonitor, previousAt, seconds)
    : undefined;
  if (signal.aborted) return;
  update((current) => {
    for (const check of checks) {
      const item = data.get(check.id);
      if (!item || !check.enabled) continue;
      const shown = current.data.get(check.id);
      data.set(
        check.id,
        withP95(
          item,
          p95Arrived.has(check.id)
            ? { p95Ms: scaled(p95Arrived.get(check.id), 1000) }
            : p95Failed.has(check.id)
              ? { p95State: 'failed' }
              : keepP95 && shown && shown.p95State !== 'loading'
                ? { p95Ms: shown.p95Ms, p95State: shown.p95State }
                : { p95State: 'loading' },
        ),
      );
    }
    return reuseUnchanged(current, {
      data,
      errors,
      loading: false,
      p95Loading: anyP95Loading(data),
      from,
      to,
      stepSeconds: step,
      previous,
    });
  });
  request.onShown?.();
  await Promise.all(
    p95Loads.map(async ({ ids, load }) => {
      let values: Map<string, number> | undefined;
      try {
        values = await load;
      } catch {
        values = undefined;
      }
      if (signal.aborted) return;
      update((current) => {
        const next = new Map(current.data);
        for (const id of ids) {
          const item = next.get(id);
          if (!item) continue;
          next.set(
            id,
            withP95(
              item,
              values ? { p95Ms: scaled(values.get(id), 1000) } : { p95State: 'failed' },
            ),
          );
        }
        return reuseUnchanged(current, {
          ...current,
          data: next,
          p95Loading: anyP95Loading(next),
        });
      });
    }),
  );
};

const withP95 = (item: MonitorData, p95: Pick<MonitorData, 'p95Ms' | 'p95State'>): MonitorData => {
  const next: MonitorData = { ...item };
  delete next.p95Ms;
  delete next.p95State;
  if (p95.p95Ms !== undefined) next.p95Ms = p95.p95Ms;
  if (p95.p95State) next.p95State = p95.p95State;
  return next;
};

const anyP95Loading = (data: Map<string, MonitorData>) =>
  [...data.values()].some((item) => item.p95State === 'loading');

/**
 * The latest run per monitor and location, each monitor over its own status
 * window, so a location that stopped reporting drops out instead of keeping
 * its last state for hours. One query pair per distinct window. `at` (Unix ms)
 * asks what it was then instead of now.
 */
const latestStatus = async (
  group: CheckView[],
  query: Query,
  at?: number,
): Promise<PreviousStatus> => {
  const up: PromQLSeries[] = [];
  const warn: PromQLSeries[] = [];
  await Promise.all(
    [...groupBy(group, (check) => statusWindow(check.intervalSeconds))].map(
      async ([window, members]) => {
        const [ups, warns] = await queryInChunks(members, (ids) => {
          const only = idsMatcher(ids, group.length);
          return Promise.all([
            query.instant(
              `min by (check_id, location) (last_over_time(${selector('synthetics_up', only)}[${window}s]))`,
              { at },
            ),
            query.instant(
              `max by (check_id, location) (last_over_time(${selector('synthetics_warn', only)}[${window}s]))`,
              { at },
            ),
          ]);
        });
        // A query without the ID matcher answers for every monitor; keep
        // only this window's.
        const ids = new Set(members.map((check) => check.id));
        up.push(...(ups?.series ?? []).filter((item) => ids.has(item.labels.check_id)));
        warn.push(...(warns?.series ?? []).filter((item) => ids.has(item.labels.check_id)));
      },
    ),
  );
  return { up: indexBy(up, 'check_id'), warn: indexBy(warn, 'check_id') };
};

/**
 * p95 over the range per monitor (its slowest location's), one query per
 * chunk of the destination's monitors, as many as before it had its own.
 */
const p95Values = async (
  group: CheckView[],
  query: Query,
  seconds: number,
  align: number,
): Promise<Map<string, number>> => {
  const intervalOf = new Map(group.map((check) => [check.id, check.intervalSeconds]));
  const [p95] = await queryInChunks(group, (ids) => {
    const only = idsMatcher(ids, group.length);
    const resolution = quantileResolution(Math.min(...ids.map((id) => intervalOf.get(id) ?? 60)));
    return Promise.all([
      query.instant(
        `max by (check_id) (${mergedQuantile(0.95, 'check_id, location', selector('synthetics_duration_seconds', 'phase="total"', only), seconds, resolution)})`,
        { alignSeconds: align },
      ),
    ]);
  });
  return latestBy(p95?.series ?? [], 'check_id');
};

/** Uptime and certificate days over the range, uptime leaving maintenance out. */
const rangeValues = async (
  group: CheckView[],
  inMaintenance: CheckView[],
  intervals: Map<string, Interval[]>,
  query: Query,
  window: { seconds: number; from: number; to: number; uptimeStep: number; align: number },
): Promise<RangeValues> => {
  const { seconds, from, to, uptimeStep, align } = window;
  const [[uptime, cert], [passed, runs]] = await Promise.all([
    queryInChunks(group, (ids) => {
      const only = idsMatcher(ids, group.length);
      return Promise.all([
        query.instant(passRatio('check_id', only, seconds), { alignSeconds: align }),
        query.instant(
          `min by (check_id) (last_over_time(${selector('synthetics_cert_expiry_seconds', only)}[${CERT_WINDOW}]))`,
          { alignSeconds: align },
        ),
      ]);
    }),
    inMaintenance.length
      ? queryInChunks(inMaintenance, (ids) => {
          const only = idsMatcher(ids, group.length);
          const up = selector('synthetics_up', only);
          // The point at t covers (t - step, t]: start a step in so none
          // reaches before the range.
          return Promise.all([
            query.ranged(
              `sum by (check_id) (sum_over_time(${up}[${uptimeStep}s]))`,
              from + uptimeStep * 1000,
              to,
              uptimeStep,
            ),
            query.ranged(
              `sum by (check_id) (count_over_time(${up}[${uptimeStep}s]))`,
              from + uptimeStep * 1000,
              to,
              uptimeStep,
            ),
          ]);
        })
      : [EMPTY, EMPTY],
  ]);
  const values: RangeValues = {
    uptime: latestBy(uptime?.series ?? [], 'check_id'),
    cert: latestBy(cert?.series ?? [], 'check_id'),
  };
  const passedBy = indexBy(passed?.series ?? [], 'check_id');
  const runsBy = indexBy(runs?.series ?? [], 'check_id');
  for (const check of inMaintenance) {
    values.uptime.set(
      check.id,
      uptimeExcluding(
        passedBy.get(check.id)?.[0]?.points ?? [],
        runsBy.get(check.id)?.[0]?.points ?? [],
        uptimeStep,
        intervals.get(check.id) ?? [],
      ),
    );
  }
  return values;
};

/**
 * Monitors per status at `at`: their own results then, Impacted by parents down then, and
 * Maintenance for an occurrence active then. A monitor disabled now counts as Off.
 */
const previousCounts = (
  checks: CheckView[],
  own: Map<string, MonitorStatus>,
  byMonitor: Map<string, MaintenanceOccurrence[]>,
  at: number,
  seconds: number,
): PreviousCounts => {
  const statusOf = (check: CheckView): MonitorStatus =>
    check.enabled ? (own.get(check.id) ?? 'none') : 'off';
  const impacted = impactedBy(checks, statusOf);
  const counts: Partial<Record<MonitorStatus, number>> = {};
  for (const check of checks) {
    const status = withMaintenance(
      impacted.has(check.id) ? 'impacted' : statusOf(check),
      !!activeFor(check.id, byMonitor.get(check.id) ?? NO_MAINTENANCE, at),
    );
    counts[status] = (counts[status] ?? 0) + 1;
  }
  return { seconds, counts };
};

const scaled = (value: number | undefined, factor: number) =>
  value === undefined ? undefined : value * factor;
