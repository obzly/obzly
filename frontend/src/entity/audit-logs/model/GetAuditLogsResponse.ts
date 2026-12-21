import type { AuditLog } from './AuditLog';

export interface GetAuditLogsResponse {
  auditLogs: AuditLog[];
  total: number;
  limit: number;
  offset: number;
  /** total stopped counting at a cap: there are at least this many. */
  totalCapped?: boolean;
  /** Pass as cursor for the next page; absent on the last page (and when sorted by user). */
  nextCursor?: string;
}
