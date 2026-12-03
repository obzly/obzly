import { type MonitorStatus, STATUS_ORDER } from './status';

/** Statuses that need a look now: they lead the availability timeline. */
const PROBLEM_STATUSES: ReadonlySet<MonitorStatus> = new Set(['down', 'impacted', 'warn']);

export interface AvailabilityRow<T> {
  item: T;
  name: string;
  status: MonitorStatus;
  /** Uptime over the range, 0 to 1; undefined without results. */
  uptime?: number;
}

/**
 * Monitors down, impacted or degraded now first, then the rest; within each,
 * the lowest uptime first (no uptime last), then the worse status, then name.
 */
export const byAvailability = <T>(
  rows: AvailabilityRow<T>[],
  byText: (a: string, b: string) => number,
) =>
  [...rows].sort(
    (a, b) =>
      Number(!PROBLEM_STATUSES.has(a.status)) - Number(!PROBLEM_STATUSES.has(b.status)) ||
      (a.uptime ?? Infinity) - (b.uptime ?? Infinity) ||
      STATUS_ORDER[a.status] - STATUS_ORDER[b.status] ||
      byText(a.name, b.name),
  );
