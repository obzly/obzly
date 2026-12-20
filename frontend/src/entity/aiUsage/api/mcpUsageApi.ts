import { getApplicationServer } from '../../../constants';
import RequestOptions from '../../../shared/api/RequestOptions';
import { apiHelper } from '../../../shared/api/apiHelper';
import type { McpUsage, McpUsageParams } from '../model/McpUsage';

export const mcpUsageApi = {
  // MCP calls are recorded where MCP is served: this server (the control
  // plane), not the selected Site.
  getUsage: (params: McpUsageParams): Promise<McpUsage> => {
    const query = new URLSearchParams({ from: params.from, to: params.to });
    if (params.all) query.set('all', 'true');
    return apiHelper.fetchGetJson(
      `${getApplicationServer()}/api/v1/audit-logs/mcp-usage?${query.toString()}`,
      new RequestOptions(),
    );
  },
};
