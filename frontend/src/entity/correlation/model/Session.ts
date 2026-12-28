export type TriggerType =
  'error_log' | 'span_error_status' | 'metric_threshold' | 'trace_id_link' | 'monitor_down';

export interface Session {
  id: string;
  projectId: string;
  /** The monitor's name when monitorId is set. */
  serviceName: string;
  windowStart: string;
  windowEnd: string;
  // Plain string so an unknown trigger type still renders.
  triggerType: string;
  triggerSummary?: string;
  createdAt: string;

  // Older Sites omit everything below.
  /** Set when the incident is a synthetic monitor's. */
  monitorId?: string;
  /** Every service of the incident, sorted. */
  services?: string[];
  /** A monitor's failed runs. */
  errorLogs?: number;
  errorSpans?: number;
  /** How long after windowEnd the incident still counts as open. */
  quietSeconds?: number;
}

export interface ListSessionsResponse {
  sessions: Session[];
}
