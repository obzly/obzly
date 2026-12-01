import { useEffect, useState } from 'react';

import { IS_CONTROL_PLANE } from '../../../constants';
import { projectApi } from '../../../entity/projects';
import { type Site, sitesApi } from '../../../entity/sites';
import { siteLabel } from '../../../shared/site';

export interface ScopeSiteOption {
  id: string;
  label: string;
}

export interface ScopeProjectOption {
  id: string;
  name: string;
  /** The Site it lives on; '' on a single install. */
  siteId: string;
}

/**
 * The Sites (control plane only) and projects a token can be limited to:
 * the ones the signed-in user can reach. A Site that refuses is skipped.
 */
export const useTokenScopeOptions = (
  enabled = true,
): { sites: ScopeSiteOption[]; projects: ScopeProjectOption[]; isLoading: boolean } => {
  const [sites, setSites] = useState<ScopeSiteOption[]>([]);
  const [projects, setProjects] = useState<ScopeProjectOption[]>([]);
  const [isLoading, setLoading] = useState(enabled);

  useEffect(() => {
    if (!enabled) return;
    let cancelled = false;

    const load = async () => {
      setLoading(true);
      try {
        if (!IS_CONTROL_PLANE) {
          const response = await projectApi.getProjects();
          if (!cancelled) {
            setProjects(
              response.projects
                .filter((project) => !project.isSystem)
                .map((project) => ({ id: project.id, name: project.name, siteId: '' })),
            );
          }
          return;
        }

        const reachable: Site[] = await sitesApi.listSites();
        const perSite = await Promise.all(
          reachable.map(async (site) => {
            try {
              const response = await projectApi.getProjectsOnSite(site.id);
              return response.projects
                .filter((project) => !project.isSystem)
                .map((project) => ({ id: project.id, name: project.name, siteId: site.id }));
            } catch {
              return [];
            }
          }),
        );
        if (!cancelled) {
          setSites(reachable.map((site) => ({ id: site.id, label: siteLabel(site) })));
          setProjects(perSite.flat());
        }
      } catch {
        if (!cancelled) {
          setSites([]);
          setProjects([]);
        }
      } finally {
        if (!cancelled) setLoading(false);
      }
    };

    load();
    return () => {
      cancelled = true;
    };
  }, [enabled]);

  return { sites, projects, isLoading };
};
