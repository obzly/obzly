import {
  TOOLSET_ALL,
  TOOLSET_CORE,
  TOOLSET_WRITE,
  type TokenScope,
  type ToolsetInfo,
} from '../../../entity/users/model/AccessToken';
import type { ScopeProjectOption, ScopeSiteOption } from './useTokenScopeOptions';

/** A new token: every site and project, core tools only. */
export const defaultTokenScope = (): TokenScope => ({ sites: [], projects: [], toolsets: [] });

/** The toolsets a user picks (core and write are not picked here; all means every one). */
export const pickedToolsets = (scope: TokenScope, toolsets: ToolsetInfo[]): string[] => {
  const picked = scope.toolsets.includes(TOOLSET_ALL)
    ? toolsets.map((toolset) => toolset.name)
    : scope.toolsets;
  return picked.filter((name) => name !== TOOLSET_CORE && name !== TOOLSET_WRITE);
};

export const toolsetSummary = (scope: TokenScope, toolsets: ToolsetInfo[]): string => {
  if (scope.toolsets.includes(TOOLSET_ALL)) return 'All tools';
  const titles = [TOOLSET_CORE, ...pickedToolsets(scope, toolsets)].map(
    (name) => toolsets.find((toolset) => toolset.name === name)?.title ?? name,
  );
  return titles.join(', ');
};

export const siteSummary = (scope: TokenScope, sites: ScopeSiteOption[]): string => {
  if (scope.sites.length === 0) return 'All sites';
  return scope.sites.map((id) => sites.find((site) => site.id === id)?.label ?? id).join(', ');
};

export const projectSummary = (scope: TokenScope, projects: ScopeProjectOption[]): string => {
  if (scope.projects.length === 0) return 'All projects';
  return scope.projects
    .map((id) => projects.find((project) => project.id === id)?.name ?? `${id.slice(0, 8)}…`)
    .join(', ');
};
