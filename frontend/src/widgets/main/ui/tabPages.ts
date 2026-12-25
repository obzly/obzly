import { lazyComponent } from '../../../shared/ui/lazyComponent';

// Each tab is its own chunk, fetched the first time it opens. Import the
// component file, not the feature's index: a static import of the index
// elsewhere would pull the page back into the main chunk.
export const AiObservabilityComponent = lazyComponent(
  () => import('../../../features/aiObservability/ui/AiObservabilityComponent'),
  'AiObservabilityComponent',
);
export const AlertsComponent = lazyComponent(
  () => import('../../../features/alerts/ui/AlertsComponent'),
  'AlertsComponent',
);
export const CostComponent = lazyComponent(
  () => import('../../../features/cost/ui/CostComponent'),
  'CostComponent',
);
export const CreateProjectDialogComponent = lazyComponent(
  () => import('../../../features/projects/ui/CreateProjectDialogComponent'),
  'CreateProjectDialogComponent',
  { fallback: null },
);
export const DashboardsComponent = lazyComponent(
  () => import('../../../features/dashboards/ui/DashboardsComponent'),
  'DashboardsComponent',
);
export const InfrastructureComponent = lazyComponent(
  () => import('../../../features/infrastructure/ui/InfrastructureComponent'),
  'InfrastructureComponent',
);
export const OrganizationsComponent = lazyComponent(
  () => import('../../../features/organizations/ui/OrganizationsComponent'),
  'OrganizationsComponent',
);
export const OverviewComponent = lazyComponent(
  () => import('../../../features/overview/ui/OverviewComponent'),
  'OverviewComponent',
);
export const PostureComponent = lazyComponent(
  () => import('../../../features/posture/ui/PostureComponent'),
  'PostureComponent',
);
export const ProfileComponent = lazyComponent(
  () => import('../../../features/users/ui/ProfileComponent'),
  'ProfileComponent',
);
export const ProjectSettingsGroupComponent = lazyComponent(
  () => import('../../../features/projects/ui/ProjectSettingsGroupComponent'),
  'ProjectSettingsGroupComponent',
);
export const QueryComponentComponent = lazyComponent(
  () => import('../../../features/query/ui/QueryComponent'),
  'QueryComponentComponent',
);
export const RumComponent = lazyComponent(
  () => import('../../../features/rum/ui/RumComponent'),
  'RumComponent',
);
export const ServiceMapComponent = lazyComponent(
  () => import('../../../features/serviceMap/ui/ServiceMapComponent'),
  'ServiceMapComponent',
);
export const SessionsListComponent = lazyComponent(
  () => import('../../../features/incidents/ui/SessionsListComponent'),
  'SessionsListComponent',
);
export const SettingsComponent = lazyComponent(
  () => import('../../../features/settings/ui/SettingsComponent'),
  'SettingsComponent',
);
export const SyntheticsComponent = lazyComponent(
  () => import('../../../features/synthetics/ui/SyntheticsComponent'),
  'SyntheticsComponent',
);
export const TracesComponent = lazyComponent(
  () => import('../../../features/traces/ui/TracesComponent'),
  'TracesComponent',
);
export const UsersComponent = lazyComponent(
  () => import('../../../features/users/ui/UsersComponent'),
  'UsersComponent',
);
