const labels: Record<string, string> = {
  timeout: 'Took longer than the tool time limit',
  canceled: 'The client left before the answer',
  bad_arguments: "Arguments the tool doesn't accept",
  missing_site: 'No site given',
  missing_project: 'No project given',
  query_id: 'Unknown, expired or unfinished query',
  scope: "Outside the token's sites, projects, toolsets or access",
  rate_limited: 'Over the call limit (one entry per token and minute)',
  too_large: 'The result was too large',
  internal: 'Internal error in Obzly',
  refused: "Turned down for its arguments, scope or limits (older entries don't say which)",
  failed: 'Failed (recorded before v1.3.4, no reason kept)',
};

/** A failure kind from the MCP audit log, in words. */
export const mcpFailureLabel = (kind: string): string => {
  const site = /^site_(\d{3})$/.exec(kind);
  if (site) return `The Site answered ${site[1]}`;
  return labels[kind] ?? kind;
};
