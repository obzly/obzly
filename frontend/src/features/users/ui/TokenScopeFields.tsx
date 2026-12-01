import { LoadingOutlined } from '@ant-design/icons';
import { Checkbox, Select, Spin } from 'antd';
import type { JSX } from 'react';

import { IS_CONTROL_PLANE } from '../../../constants';
import {
  TOOLSET_CORE,
  TOOLSET_WRITE,
  type TokenScope,
  type ToolsetInfo,
} from '../../../entity/users';
import { pickedToolsets } from '../lib/tokenScope';
import type { ScopeProjectOption, ScopeSiteOption } from '../lib/useTokenScopeOptions';

interface Props {
  value: TokenScope;
  onChange: (scope: TokenScope) => void;
  toolsets: ToolsetInfo[];
  sites: ScopeSiteOption[];
  projects: ScopeProjectOption[];
  isLoading: boolean;
  /** Offer the write toolset (a token that has write access); otherwise it is chosen elsewhere. */
  offerWrite?: boolean;
}

/** Sites, projects and toolsets a token or connected app may use over MCP. */
export const TokenScopeFields = ({
  value,
  onChange,
  toolsets,
  sites,
  projects,
  isLoading,
  offerWrite = false,
}: Props): JSX.Element => {
  const picked = pickedToolsets(value, toolsets);
  const hasWrite = value.toolsets.includes(TOOLSET_WRITE);
  const core = toolsets.find((toolset) => toolset.name === TOOLSET_CORE);
  const optional = toolsets.filter(
    (toolset) => toolset.name !== TOOLSET_CORE && (offerWrite || toolset.name !== TOOLSET_WRITE),
  );
  const shownProjects =
    value.sites.length > 0
      ? projects.filter((project) => value.sites.includes(project.siteId))
      : projects;
  const siteLabelOf = (id: string) => sites.find((site) => site.id === id)?.label ?? id;

  const setToolset = (name: string, on: boolean) => {
    const next = new Set([...picked, ...(hasWrite ? [TOOLSET_WRITE] : [])]);
    if (on) next.add(name);
    else next.delete(name);
    onChange({ ...value, toolsets: [...next] });
  };

  return (
    <div className="flex flex-col gap-3">
      {IS_CONTROL_PLANE && (
        <div>
          <div className="mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">Sites</div>
          <Select
            mode="multiple"
            className="w-full"
            placeholder="All sites you can access"
            loading={isLoading}
            value={value.sites}
            options={sites.map((site) => ({ value: site.id, label: site.label }))}
            onChange={(chosen: string[]) =>
              onChange({
                ...value,
                sites: chosen,
                projects:
                  chosen.length > 0
                    ? value.projects.filter((id) =>
                        projects.some((p) => p.id === id && chosen.includes(p.siteId)),
                      )
                    : value.projects,
              })
            }
            optionFilterProp="label"
            allowClear
          />
        </div>
      )}

      <div>
        <div className="mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">Projects</div>
        <Select
          mode="multiple"
          className="w-full"
          placeholder="All projects you can access"
          loading={isLoading}
          value={value.projects}
          options={shownProjects.map((project) => ({
            value: project.id,
            label: IS_CONTROL_PLANE
              ? `${siteLabelOf(project.siteId)} · ${project.name}`
              : project.name,
          }))}
          onChange={(chosen: string[]) => onChange({ ...value, projects: chosen })}
          optionFilterProp="label"
          notFoundContent={isLoading ? <Spin indicator={<LoadingOutlined spin />} /> : undefined}
          allowClear
        />
        <div className="mt-1 text-xs text-gray-500 dark:text-gray-400">
          Leave empty for every project your account can see, including new ones.
        </div>
      </div>

      <div>
        <div className="mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">Tools</div>
        <div className="flex flex-col gap-1.5 rounded-lg border border-gray-200 p-3 dark:border-gray-700">
          {core && (
            <Checkbox checked disabled>
              <span className="text-sm text-gray-800 dark:text-gray-100">{core.title}</span>
              <span className="ml-1 text-xs text-gray-500 dark:text-gray-400">
                {core.description}
              </span>
            </Checkbox>
          )}
          {optional.map((toolset) => (
            <Checkbox
              key={toolset.name}
              checked={toolset.name === TOOLSET_WRITE ? hasWrite : picked.includes(toolset.name)}
              onChange={(e) => setToolset(toolset.name, e.target.checked)}
            >
              <span className="text-sm text-gray-800 dark:text-gray-100">{toolset.title}</span>
              <span className="ml-1 text-xs text-gray-500 dark:text-gray-400">
                {toolset.description}
              </span>
            </Checkbox>
          ))}
        </div>
        <div className="mt-1 text-xs text-gray-500 dark:text-gray-400">
          Fewer tools keep the assistant&apos;s context small; you can change them later.
        </div>
      </div>
    </div>
  );
};
