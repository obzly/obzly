export interface AuditLog {
  id: string;
  userId?: string;
  projectId?: string;
  message: string;
  createdAt: string;
  userEmail?: string;
  userName?: string;
  projectName?: string;
  /** The access token or connected app an MCP entry was made with. */
  tokenId?: string | null;
  category?: 'mcp' | null;
}
