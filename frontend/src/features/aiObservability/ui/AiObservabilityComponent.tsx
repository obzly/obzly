import React, { useState } from 'react';

import type { RuleRequest } from '../../../entity/alerting';
import { PageHeader } from '../../../shared/ui/v2';
import { AgentsComponent } from './AgentsComponent';
import { AiSettingsComponent } from './AiSettingsComponent';
import { BudgetsComponent } from './BudgetsComponent';
import { ClaudeCodeUsageComponent } from './ClaudeCodeUsageComponent';
import { CodingAgentsComponent } from './CodingAgentsComponent';
import { LlmAppsComponent } from './LlmAppsComponent';
import { McpUsageComponent } from './McpUsageComponent';
import { ModelPricesComponent } from './ModelPricesComponent';
import { PillTabs } from './bits';

interface Props {
  projectId: string;
  contentHeight: number;
  onOpenDataSources: () => void;
  onOpenTrace: (traceId: string, at: string) => void;
  /** Project owners and admins manage budgets and model prices. */
  canManage: boolean;
  /** Obzly admins see every user's MCP calls. */
  isAdmin: boolean;
  onCreateAlert?: (draft: Partial<RuleRequest>) => void;
}

type SectionKey =
  'claude-code' | 'coding-agents' | 'llm-apps' | 'agents' | 'mcp' | 'budgets' | 'settings';

const SECTION_TABS: { key: SectionKey; label: string }[] = [
  { key: 'claude-code', label: 'Claude Code' },
  { key: 'coding-agents', label: 'Codex & Gemini' },
  { key: 'llm-apps', label: 'LLM apps' },
  { key: 'agents', label: 'Agents' },
  { key: 'mcp', label: 'Obzly MCP' },
  { key: 'budgets', label: 'Budgets' },
  { key: 'settings', label: 'Settings' },
];

const SECTIONS: SectionKey[] = SECTION_TABS.map((tab) => tab.key);

const SECTION_STORAGE_KEY = 'ai_observability_section';

const readStoredSection = (): SectionKey => {
  try {
    const stored = localStorage.getItem(SECTION_STORAGE_KEY) as SectionKey | null;
    return stored && SECTIONS.includes(stored) ? stored : 'claude-code';
  } catch {
    return 'claude-code';
  }
};

export const AiObservabilityComponent = ({
  projectId,
  contentHeight,
  onOpenDataSources,
  onOpenTrace,
  canManage,
  isAdmin,
  onCreateAlert,
}: Props): React.JSX.Element => {
  const [section, setSection] = useState<SectionKey>(readStoredSection);

  const changeSection = (key: SectionKey) => {
    setSection(key);
    try {
      localStorage.setItem(SECTION_STORAGE_KEY, key);
    } catch {
      // Storage unavailable (private mode); the section just isn't remembered.
    }
  };

  return (
    <div className="flex grow">
      <div className="w-full overflow-y-auto" style={{ height: contentHeight }}>
        <div className="flex max-w-[1400px] flex-col gap-5 px-1 pt-2 pb-8">
          <PageHeader
            title="AI Observability"
            subtitle="Coding agents, LLM apps and agents for this project: spend, tokens, latency and failures"
            actions={
              <PillTabs
                items={SECTION_TABS}
                active={section}
                onChange={changeSection}
                label="AI Observability views"
              />
            }
          />
          {/* Only the open section is mounted, as before (destroyOnHidden). */}
          {section === 'claude-code' && (
            <ClaudeCodeUsageComponent projectId={projectId} onOpenDataSources={onOpenDataSources} />
          )}
          {section === 'llm-apps' && (
            <LlmAppsComponent
              projectId={projectId}
              onOpenDataSources={onOpenDataSources}
              onOpenTrace={onOpenTrace}
              onOpenPrices={() => changeSection('settings')}
              canManage={canManage}
              onCreateAlert={onCreateAlert}
            />
          )}
          {section === 'coding-agents' && (
            <CodingAgentsComponent
              projectId={projectId}
              onOpenDataSources={onOpenDataSources}
              onOpenPrices={() => changeSection('settings')}
            />
          )}
          {section === 'agents' && (
            <AgentsComponent
              projectId={projectId}
              onOpenDataSources={onOpenDataSources}
              onOpenTrace={onOpenTrace}
            />
          )}
          {section === 'mcp' && <McpUsageComponent isAdmin={isAdmin} />}
          {section === 'budgets' && (
            <BudgetsComponent projectId={projectId} canManage={canManage} />
          )}
          {section === 'settings' && (
            <>
              <AiSettingsComponent projectId={projectId} canManage={canManage} />
              <ModelPricesComponent projectId={projectId} canManage={canManage} />
            </>
          )}
        </div>
      </div>
    </div>
  );
};
