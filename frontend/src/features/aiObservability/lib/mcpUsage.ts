/** A failure kind from the MCP audit log, in words. */
export const mcpFailureLabel = (kind: string): string => {
  if (kind === 'timeout') return 'Took longer than the tool time limit';
  if (kind === 'canceled') return 'The client left before the answer';
  if (kind === 'refused') return "Outside the token's sites, projects or toolsets";
  if (kind === 'failed') return 'Failed (recorded before v1.3.4, no reason kept)';
  const site = /^site_(\d{3})$/.exec(kind);
  if (site) return `The Site answered ${site[1]}`;
  return kind;
};
