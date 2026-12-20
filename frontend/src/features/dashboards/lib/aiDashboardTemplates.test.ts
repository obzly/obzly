import { describe, expect, it } from 'vitest';

import type { Tab, Variable } from '../../../entity/dashboards';
import {
  azureOpenAiTabs,
  azureOpenAiVariables,
  bedrockTabs,
  bedrockVariables,
  codingAgentsTabs,
  codingAgentsVariables,
  llmAppsTabs,
  llmAppsVariables,
} from './aiDashboardTemplates';
import { dashboardTemplates } from './dashboardTemplates';
import { applyVariablesToPanel } from './dashboardVariables';

const templates: [string, () => Tab[], Variable[], string[]][] = [
  [
    'llm-apps-metrics',
    llmAppsTabs,
    llmAppsVariables,
    [
      'gen_ai_client_token_usage_sum',
      'gen_ai_client_operation_duration_bucket',
      'gen_ai_usage_cost',
    ],
  ],
  [
    'codex-gemini-cli',
    codingAgentsTabs,
    codingAgentsVariables,
    ['codex_turn_cost_microusd', 'codex_turn_token_usage', 'gemini_cli_token_usage'],
  ],
  ['amazon-bedrock', bedrockTabs, bedrockVariables, ['AWS_Bedrock_Invocations', 'stat="Sum"']],
  [
    'azure-openai',
    azureOpenAiTabs,
    azureOpenAiVariables,
    ['azure_azureopenairequests_total', 'metadata_StatusCode="429"'],
  ],
];

describe('AI dashboard templates', () => {
  it.each(templates)(
    '%s is offered and resolves its own variables',
    (key, build, variables, names) => {
      expect(dashboardTemplates.some((template) => template.key === key)).toBe(true);
      const panels = build().flatMap((tab) => tab.panels);
      const keys = new Set(variables.map((variable) => variable.key));
      for (const panel of panels) {
        for (const [, name] of panel.promQuery!.matchAll(/\$\{(\w+)\}/g)) {
          expect(keys.has(name)).toBe(true);
        }
        expect(applyVariablesToPanel(panel, {}).promQuery).not.toContain('${');
        expect(panel.promQuery).not.toMatch(/\b(gen_ai|codex|gemini_cli)\.\w/);
      }
      const queries = panels.map((panel) => panel.promQuery).join('\n');
      for (const name of names) expect(queries).toContain(name);
    },
  );

  it('skips the .v2 duplicates Codex sends', () => {
    const queries = codingAgentsTabs()
      .flatMap((tab) => tab.panels)
      .map((panel) => panel.promQuery)
      .join('\n');
    expect(queries).not.toContain('v2');
  });

  it('keeps every panel inside the 12-column grid', () => {
    for (const [, build] of templates) {
      for (const panel of build().flatMap((tab) => tab.panels)) {
        expect(panel.gridPos.x + panel.gridPos.w).toBeLessThanOrEqual(12);
      }
    }
  });
});
