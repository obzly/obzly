import type { Dashboard, DashboardImportFormat, Tab, Variable } from '../../../entity/dashboards';

/** The version Export writes; the backend's import reads it (import_obzly.go). */
export const DASHBOARD_EXPORT_VERSION = 1;

/** A dashboard as Export writes it: everything Import needs, nothing tied to this project. */
export interface DashboardExport {
  obzlyDashboard: number;
  title: string;
  description: string;
  tabs: Tab[];
  variables: Variable[];
}

export const toDashboardExport = (dashboard: Dashboard): DashboardExport => ({
  obzlyDashboard: DASHBOARD_EXPORT_VERSION,
  title: dashboard.title,
  description: dashboard.description,
  tabs: dashboard.tabs,
  variables: dashboard.variables ?? [],
});

export const dashboardExportJSON = (dashboard: Dashboard): string =>
  JSON.stringify(toDashboardExport(dashboard), null, 2);

/** "AWS WAF" -> "aws-waf.obzly-dashboard.json". */
export const dashboardExportFileName = (title: string): string => {
  const slug = title
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 80)
    .replace(/-+$/, '');
  return `${slug || 'dashboard'}.obzly-dashboard.json`;
};

/** The format a pasted or chosen export is in, when it says so; null when it can't be told. */
export const detectImportFormat = (json: string): DashboardImportFormat | null => {
  let doc: unknown;
  try {
    doc = JSON.parse(json);
  } catch {
    return null;
  }
  if (typeof doc !== 'object' || doc === null || Array.isArray(doc)) return null;
  const root = doc as Record<string, unknown>;
  if ('obzlyDashboard' in root) return 'obzly';
  const grafana = (root.dashboard ?? root) as Record<string, unknown>;
  if (typeof grafana === 'object' && grafana !== null && 'schemaVersion' in grafana) {
    return 'grafana';
  }
  return null;
};
