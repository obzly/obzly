export interface GetAuditLogsRequest {
  limit?: number;
  offset?: number;
  beforeDate?: string;
  /** nextCursor of the previous page: reads on from there instead of offset. */
  cursor?: string;
  // Global audit logs only.
  user?: string;
  action?: string;
  sortBy?: 'createdAt' | 'user';
  sortOrder?: 'asc' | 'desc';
  // Global audit logs only: MCP tool calls, resource reads and writes; one token's or app's.
  category?: 'mcp';
  tokenId?: string;
}
