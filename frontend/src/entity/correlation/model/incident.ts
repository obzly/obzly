import type { Session } from './Session';

/** An incident stays open at least this long after its last failure; older Sites send no other. */
export const ONGOING_MS = 15 * 60_000;

/** Whether the incident was still open at `now`. A monitor that runs rarely stays open longer. */
export const isOngoing = (session: Session, now: number): boolean =>
  now - Date.parse(session.windowEnd) <= Math.max(ONGOING_MS, (session.quietSeconds ?? 0) * 1000);

/** A synthetic monitor or a service an incident is about. */
export interface IncidentSubject {
  /** By monitor id, as two monitors, or a monitor and a service, can share a name. */
  key: string;
  name: string;
}

/** What the incident is named after: its monitor, or its main service. */
export const mainSubject = (session: Session): IncidentSubject =>
  session.monitorId
    ? { key: `monitor:${session.monitorId}`, name: session.serviceName }
    : { key: `service:${session.serviceName}`, name: session.serviceName };

/** The incident's services besides the main one. Empty for a monitor, and from older Sites. */
export const otherServices = (session: Session): string[] =>
  session.monitorId
    ? []
    : (session.services ?? []).filter((service) => service && service !== session.serviceName);
