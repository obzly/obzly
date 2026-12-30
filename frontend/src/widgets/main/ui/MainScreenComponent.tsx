import {
  DownOutlined,
  InfoCircleOutlined,
  LoadingOutlined,
  LogoutOutlined,
  UserOutlined,
} from '@ant-design/icons';
import { App, Button, Dropdown, Modal, Spin, Tooltip } from 'antd';
import { useEffect, useRef, useState } from 'react';

import { APP_VERSION, IS_CONTROL_PLANE, WEBSITE_URL, setCurrentSiteId } from '../../../constants';
import type { RuleRequest } from '../../../entity/alerting';
import { type DiskUsage, diskApi } from '../../../entity/disk';
import { type ProjectResponse, projectApi } from '../../../entity/projects';
import type { Site } from '../../../entity/sites';
import {
  ProjectRole,
  type UserProfile,
  UserRole,
  type UsersSettings,
  settingsApi,
  userApi,
} from '../../../entity/users';
import type { NavigateTarget } from '../../../features/infrastructure';
import type { PostureView } from '../../../features/posture';
import type { ProjectSettingsSection } from '../../../features/projects';
import { rememberSettingsTab } from '../../../features/settings/lib/tabs';
import { useScreenHeight } from '../../../shared/hooks';
import { useConfirmLeave } from '../../../shared/lib';
import {
  parseNotificationLink,
  withoutNotificationLink,
} from '../../../shared/lib/notificationLink';
import {
  ENVIRONMENT_STYLE,
  groupSites,
  scopedStorageKey,
  siteGroupKey,
  strictestEnvironment,
  useSite,
} from '../../../shared/site';
import { useTheme } from '../../../shared/theme';
import { useThemeProfileSync } from '../lib/useThemeProfileSync';
import { MobilePlaceholderComponent } from './MobilePlaceholderComponent';
import { ProjectSelectionComponent } from './ProjectSelectionComponent';
import { DarkChromeProvider, ThemeMenuComponent } from './ThemeMenuComponent';
import { LocationPickerComponent } from './locationPicker/LocationPickerComponent';
import {
  AiObservabilityComponent,
  AlertsComponent,
  CostComponent,
  CreateProjectDialogComponent,
  DashboardsComponent,
  InfrastructureComponent,
  OrganizationsComponent,
  OverviewComponent,
  PostureComponent,
  ProfileComponent,
  ProjectSettingsGroupComponent,
  QueryComponentComponent,
  RumComponent,
  ServiceMapComponent,
  SessionsListComponent,
  SettingsComponent,
  SyntheticsComponent,
  TracesComponent,
  UsersComponent,
} from './tabPages';

type TabName =
  | 'overview'
  | 'profile'
  | 'obzly-settings'
  | 'users'
  | 'organizations'
  | 'synthetics'
  | 'infrastructure'
  | 'cost'
  | 'posture'
  | 'search'
  | 'traces'
  | 'service-map'
  | 'rum'
  | 'incidents'
  | 'dashboards'
  | 'alerts'
  | 'ai-observability'
  | 'settings'
  | 'api-keys'
  | 'members'
  | 'data-sources'
  | 'endpoints';

const TAB_NAMES: TabName[] = [
  'overview',
  'profile',
  'obzly-settings',
  'users',
  'organizations',
  'synthetics',
  'infrastructure',
  'cost',
  'posture',
  'search',
  'traces',
  'service-map',
  'rum',
  'incidents',
  'dashboards',
  'alerts',
  'ai-observability',
  'settings',
  'api-keys',
  'members',
  'data-sources',
  'endpoints',
];

// Scoped per Site on a control plane (scopedStorageKey) so one Site's
// project id is never restored on another.
const SELECTED_PROJECT_STORAGE_KEY = 'selected_project_id';

const SELECTED_TAB_STORAGE_KEY = 'selected_tab';

// Tabs whose empty state depends on there being a project (or a Site).
const PROJECT_SCOPED_TABS: TabName[] = [
  'overview',
  'search',
  'traces',
  'service-map',
  'rum',
  'incidents',
  'dashboards',
  'alerts',
  'ai-observability',
  'settings',
  'api-keys',
  'data-sources',
  'endpoints',
  'members',
];

const isProjectScopedTab = (tab: TabName): boolean => PROJECT_SCOPED_TABS.includes(tab);

const PROJECT_SETTINGS_TABS: TabName[] = [
  'settings',
  'members',
  'api-keys',
  'data-sources',
  'endpoints',
];
// The project pages share one sidebar item and one page with a section list.
const isProjectSettingsTab = (tab: TabName): tab is ProjectSettingsSection =>
  PROJECT_SETTINGS_TABS.includes(tab);

// Restore the last-viewed tab so a refresh lands back on it; a first visit opens the Overview.
// Per browser tab (sessionStorage): a reload keeps the page, a new visit lands on Overview.
const readStoredTab = (): string | null => {
  try {
    return sessionStorage.getItem(SELECTED_TAB_STORAGE_KEY);
  } catch {
    return null;
  }
};

// A notification's "Open in Obzly" link this page was opened with (read once per load).
const INITIAL_LINK = parseNotificationLink(window.location.search);

const getInitialSelectedTab = (): TabName => {
  if (INITIAL_LINK) return INITIAL_LINK.tab;
  const stored = readStoredTab();
  // The Site registry moved into Obzly settings.
  if (stored === 'sites') {
    rememberSettingsTab('sites');
    return 'obzly-settings';
  }
  return TAB_NAMES.includes(stored as TabName) ? (stored as TabName) : 'overview';
};

export const MainScreenComponent = () => {
  const { message } = App.useApp();
  const { theme, definition } = useTheme();
  // Semi-dark: light pages, but the top bar and rail draw dark (`dark` scopes Tailwind's dark: to them).
  const isDarkChrome = definition.darkChrome && theme === 'light';
  const chromeClass = isDarkChrome ? 'dark' : '';
  const screenHeight = useScreenHeight();
  const contentHeight = screenHeight - 95;

  // Empty/no-op in single-site mode.
  const { sites, selectedSite, selectSite, isLoading: isSiteLoading } = useSite();

  const confirmLeave = useConfirmLeave();
  const [selectedTab, setTab] = useState<TabName>(getInitialSelectedTab);
  const setSelectedTab = (tab: TabName) => {
    if (tab !== selectedTab) confirmLeave(() => setTab(tab));
  };
  // Service the Traces tab opens filtered to (from the service map); cleared on leaving it.
  const [tracesServiceFilter, setTracesServiceFilter] = useState<string | undefined>(undefined);
  // Trace the Traces tab opens (from a log's "Open trace"); cleared on leaving it.
  const [tracesOpenTrace, setTracesOpenTrace] = useState<
    { traceId: string; at: string } | undefined
  >(
    INITIAL_LINK?.traceId
      ? { traceId: INITIAL_LINK.traceId, at: INITIAL_LINK.at ?? new Date().toISOString() }
      : undefined,
  );
  // The monitor the Synthetics tab opens (from an incident); cleared on leaving it.
  const [openMonitorId, setOpenMonitorId] = useState<string | undefined>(undefined);
  useEffect(() => {
    if (selectedTab !== 'synthetics') setOpenMonitorId(undefined);
  }, [selectedTab]);
  // The Posture view the Cost summary's links open; cleared on leaving Posture.
  const [postureView, setPostureView] = useState<PostureView | undefined>(undefined);
  useEffect(() => {
    if (selectedTab !== 'posture') setPostureView(undefined);
  }, [selectedTab]);
  useEffect(() => {
    if (selectedTab !== 'traces') {
      setTracesServiceFilter(undefined);
      setTracesOpenTrace(undefined);
    }
  }, [selectedTab]);
  // A new alert rule the Alerts tab opens (from Logs › Chart › Create alert); cleared on leaving it.
  const [alertRuleDraft, setAlertRuleDraft] = useState<Partial<RuleRequest> | undefined>();
  useEffect(() => {
    if (selectedTab !== 'alerts') setAlertRuleDraft(undefined);
  }, [selectedTab]);
  const [diskUsage, setDiskUsage] = useState<DiskUsage | undefined>(undefined);
  // centralUser is the account on this deployment (gates admin tabs and the
  // profile menu); user is the identity on the selected Site.
  const [centralUser, setCentralUser] = useState<UserProfile | undefined>(undefined);
  const [isCentralLoading, setIsCentralLoading] = useState(true);
  const [user, setUser] = useState<UserProfile | undefined>(undefined);
  const [globalSettings, setGlobalSettings] = useState<UsersSettings | undefined>(undefined);
  useThemeProfileSync(centralUser, globalSettings);

  const [projects, setProjects] = useState<ProjectResponse[]>([]);
  const [selectedProject, setSelectedProject] = useState<ProjectResponse | undefined>(undefined);
  // The project and incident a notification link opens, until applied.
  const [linkProjectId, setLinkProjectId] = useState(INITIAL_LINK?.projectId);
  const [linkSessionId, setLinkSessionId] = useState(INITIAL_LINK?.sessionId);
  // The search and dashboard a link opens, until the user leaves that tab.
  const [linkSearch, setLinkSearch] = useState(
    INITIAL_LINK?.tab === 'search'
      ? { text: INITIAL_LINK.query ?? '', from: INITIAL_LINK.from, to: INITIAL_LINK.to }
      : undefined,
  );
  const [linkDashboardId, setLinkDashboardId] = useState(INITIAL_LINK?.dashboardId);
  const [linkRum, setLinkRum] = useState(
    INITIAL_LINK?.tab === 'rum'
      ? { section: INITIAL_LINK.view, appId: INITIAL_LINK.appId }
      : undefined,
  );
  const linkSiteApplied = useRef(false);
  useEffect(() => {
    if (selectedTab !== 'incidents') setLinkSessionId(undefined);
    if (selectedTab !== 'search') setLinkSearch(undefined);
    if (selectedTab !== 'dashboards') setLinkDashboardId(undefined);
    if (selectedTab !== 'rum') setLinkRum(undefined);
  }, [selectedTab]);

  const [isLoading, setIsLoading] = useState(false);
  // The Site's own refusal relayed by the control plane; shown instead of
  // the project area, never as "Create project".
  const [siteLoadError, setSiteLoadError] = useState<string | undefined>(undefined);
  // The Site `projects` was loaded for; see loadedSiteKeyRef for why it lags.
  const [projectsSiteId, setProjectsSiteId] = useState<string | undefined>(undefined);
  const [showCreateProjectDialog, setShowCreateProjectDialog] = useState(false);
  const [isAboutModalOpen, setIsAboutModalOpen] = useState(false);

  // "Create project here" on any Site: switch to it, then open the dialog.
  const [pendingCreateSiteId, setPendingCreateSiteId] = useState<string | undefined>(undefined);
  const handleCreateOnSite = (site: Site) => {
    setPendingCreateSiteId(site.id);
    selectSite(site);
  };
  useEffect(() => {
    if (!pendingCreateSiteId || selectedSite?.id !== pendingCreateSiteId) return;
    setPendingCreateSiteId(undefined);
    setShowCreateProjectDialog(true);
  }, [pendingCreateSiteId, selectedSite?.id]);

  const handleLocationSelect = (site: Site, projectId?: string) => {
    if (site.id === selectedSite?.id) {
      const project = projects.find((p) => p.id === projectId);
      if (project) setSelectedProject(project);
      return;
    }
    // The Site-change effect restores this project once the Site's projects load.
    if (projectId) {
      localStorage.setItem(scopedStorageKey(SELECTED_PROJECT_STORAGE_KEY, site.id), projectId);
    }
    selectSite(site);
  };

  const openFromInventory = (target: NavigateTarget) => {
    if (target.logsSearch) {
      try {
        localStorage.setItem(
          `obzly-query-${target.projectId}`,
          JSON.stringify({
            mode: 'simple',
            simpleText: target.logsSearch,
            sqlText: '',
            query: null,
            sortOrder: 'desc',
          }),
        );
      } catch {
        /* the Logs tab opens with its last search */
      }
    }
    if (IS_CONTROL_PLANE) {
      const site = sites.find((s) => s.id === target.siteId);
      if (!site) {
        message.error('That Site is no longer available');
        return;
      }
      handleLocationSelect(site, target.projectId);
    } else {
      const project = projects.find((p) => p.id === target.projectId);
      if (project) setSelectedProject(project);
    }
    setSelectedTab(target.tab);
    if (target.serviceName) setTracesServiceFilter(target.serviceName);
  };

  // Which Site's projects are loaded ('' single-site, null while switching).
  // selectedSite changes a render before projects reset, so the save effect
  // would otherwise write the old Site's project id under the new Site's key.
  const loadedSiteKeyRef = useRef<string | null>(null);
  // Drops a slow response for a Site the user already switched away from.
  const activeSiteKeyRef = useRef<string>('');

  const canManageProject =
    user?.role === UserRole.ADMIN ||
    selectedProject?.userRole === ProjectRole.OWNER ||
    selectedProject?.userRole === ProjectRole.ADMIN;

  const selectedProjectStorageKey = selectedSite
    ? scopedStorageKey(SELECTED_PROJECT_STORAGE_KEY, selectedSite.id)
    : SELECTED_PROJECT_STORAGE_KEY;

  // Not Site-dependent, so admin tabs work on a control plane with no Sites yet.
  useEffect(() => {
    (async () => {
      try {
        const [me, settings] = await Promise.all([
          userApi.getCurrentUser(),
          settingsApi.getSettings(),
        ]);
        setCentralUser(me);
        setGlobalSettings(settings);
      } catch (e) {
        message.error((e as Error).message);
      }
      setIsCentralLoading(false);
    })();
  }, []);

  const loadData = async () => {
    const siteKey = selectedSite?.id ?? '';
    setIsLoading(true);
    setSiteLoadError(undefined);

    try {
      const siteUserRequest = userApi.getSiteUser();
      const [diskUsage, siteUser, projects] = await Promise.all([
        siteUserRequest.then((siteUser) => diskApi.getDiskUsage(siteUser.role)),
        siteUserRequest,
        projectApi.getProjects(),
      ]);
      if (activeSiteKeyRef.current !== siteKey) return;

      setDiskUsage(diskUsage);
      setUser(siteUser);
      loadedSiteKeyRef.current = siteKey;
      setProjects(projects.projects);
      setProjectsSiteId(siteKey);
    } catch (e) {
      if (activeSiteKeyRef.current !== siteKey) return;
      setSiteLoadError((e as Error).message);
      message.error((e as Error).message);
    }

    setIsLoading(false);
  };

  // Reset the project selection first so it never points at the previous
  // Site's project while the new Site's projects load.
  useEffect(() => {
    if (IS_CONTROL_PLANE && !selectedSite) {
      setIsLoading(false);
      return;
    }
    if (IS_CONTROL_PLANE && selectedSite) {
      // Guard against effect ordering: getApiBase() must address this Site
      // before the first call goes out.
      setCurrentSiteId(selectedSite.id);
    }
    activeSiteKeyRef.current = selectedSite?.id ?? '';
    loadedSiteKeyRef.current = null;
    setProjectsSiteId(undefined);
    setSelectedProject(undefined);
    setProjects([]);
    loadData();
  }, [selectedSite?.id]);

  useEffect(() => {
    if (!selectedProject && projects.length > 0) {
      const previouslySelectedProjectId = localStorage.getItem(selectedProjectStorageKey);
      const previouslySelectedProject = projects.find(
        (project) => project.id === previouslySelectedProjectId,
      );
      // Never default into the system project; an admin opens it on purpose.
      // The Site picker doesn't list it, so don't restore it there either.
      const restorable =
        previouslySelectedProject && !(IS_CONTROL_PLANE && previouslySelectedProject.isSystem)
          ? previouslySelectedProject
          : undefined;
      const projectToSelect = restorable || projects.find((project) => !project.isSystem);
      if (projectToSelect) setSelectedProject(projectToSelect);
    }
  }, [projects, selectedProject, selectedProjectStorageKey]);

  useEffect(() => {
    if (selectedProject && loadedSiteKeyRef.current === (selectedSite?.id ?? '')) {
      localStorage.setItem(selectedProjectStorageKey, selectedProject.id);
    }
  }, [selectedProject, selectedProjectStorageKey]);

  // A notification link: drop it from the address (a reload shouldn't reopen it), switch to its
  // Site, then select its project once that Site's projects are loaded.
  useEffect(() => {
    if (!INITIAL_LINK) return;
    window.history.replaceState(
      null,
      '',
      window.location.pathname + withoutNotificationLink(window.location.search),
    );
  }, []);
  useEffect(() => {
    if (!INITIAL_LINK?.siteId || !IS_CONTROL_PLANE || linkSiteApplied.current) return;
    const site = sites.find((s) => s.id === INITIAL_LINK.siteId);
    if (!site) return;
    linkSiteApplied.current = true;
    if (site.id !== selectedSite?.id) selectSite(site);
  }, [sites, selectedSite?.id]);
  useEffect(() => {
    if (!linkProjectId || projects.length === 0) return;
    if (IS_CONTROL_PLANE && INITIAL_LINK?.siteId && selectedSite?.id !== INITIAL_LINK.siteId)
      return;
    const project = projects.find((p) => p.id === linkProjectId);
    setLinkProjectId(undefined);
    if (project) setSelectedProject(project);
  }, [projects, linkProjectId, selectedSite?.id]);

  useEffect(() => {
    try {
      sessionStorage.setItem(SELECTED_TAB_STORAGE_KEY, selectedTab);
    } catch {
      /* a reload opens Overview */
    }
  }, [selectedTab]);

  const handleCreateProject = () => {
    setShowCreateProjectDialog(true);
  };

  const handleProjectCreated = async (newProject: ProjectResponse) => {
    try {
      const projectsResponse = await projectApi.getProjects();
      setProjects(projectsResponse.projects);
      setSelectedProject(newProject);
      setTab('overview');
    } catch (e) {
      message.error((e as Error).message);
    }
  };

  // The selected Site name's environment colours a strip under the navbar.
  const selectedGroup =
    selectedSite && groupSites(sites).find((group) => group.key === siteGroupKey(selectedSite));
  const selectedEnvironment = selectedGroup ? strictestEnvironment(selectedGroup.sites) : '';

  const isUsedMoreThan95Percent =
    diskUsage && diskUsage.usedSpaceBytes / diskUsage.totalSpaceBytes > 0.95;

  return (
    <>
      <div className="[@media(min-width:450px)]:hidden">
        <MobilePlaceholderComponent />
      </div>

      <div
        style={{ height: screenHeight }}
        className="hidden bg-gray-50 p-3 dark:bg-gray-900 [@media(min-width:450px)]:block"
      >
        <DarkChromeProvider enabled={isDarkChrome}>
          <div
            className={`${chromeClass} relative mb-3 flex h-[60px] items-center rounded-2xl border border-gray-200 bg-white p-3 dark:border-gray-700 dark:bg-gray-800`}
          >
            {selectedEnvironment && (
              <div
                aria-hidden="true"
                className={`absolute inset-x-3 bottom-0 h-[3px] rounded-full ${ENVIRONMENT_STYLE[selectedEnvironment].strip}`}
              />
            )}
            <div className="flex items-center gap-3 hover:opacity-80">
              <button
                type="button"
                onClick={() => setSelectedTab('overview')}
                aria-label="Overview"
                className="cursor-pointer"
              >
                <img className="h-[35px] w-[35px]" src="/logo.svg" />
              </button>
            </div>

            {IS_CONTROL_PLANE ? (
              sites.length > 0 && (
                <div className="ml-6 max-[560px]:ml-3">
                  <LocationPickerComponent
                    sites={sites}
                    selectedSite={selectedSite}
                    projects={projects}
                    projectsSiteId={projectsSiteId}
                    isLoadingProjects={isLoading}
                    selectedProject={selectedProject}
                    isAdmin={centralUser?.role === UserRole.ADMIN}
                    onSelect={(site, projectId) =>
                      confirmLeave(() => handleLocationSelect(site, projectId))
                    }
                    onCreateProject={(site) => confirmLeave(() => handleCreateOnSite(site))}
                  />
                </div>
              )
            ) : (
              <div className="ml-6 max-[560px]:ml-3">
                {!isLoading && (
                  <ProjectSelectionComponent
                    projects={projects}
                    selectedProject={selectedProject}
                    onCreateProject={handleCreateProject}
                    onProjectSelect={(project) => confirmLeave(() => setSelectedProject(project))}
                  />
                )}
              </div>
            )}

            <div className="mr-3 ml-auto flex items-center gap-5 max-[560px]:mr-0 max-[560px]:gap-2">
              {isUsedMoreThan95Percent && diskUsage && (
                <Tooltip title="To make backups locally and restore them, you need to have enough space on your disk. For restore, you need to have same amount of space that the backup size.">
                  <div
                    className={`cursor-pointer text-center text-xs ${isUsedMoreThan95Percent ? 'text-red-500' : 'text-gray-500 dark:text-gray-300'}`}
                  >
                    {(diskUsage.usedSpaceBytes / 1024 ** 3).toFixed(1)} of{' '}
                    {(diskUsage.totalSpaceBytes / 1024 ** 3).toFixed(1)} GB
                    <br />
                    ROM used (
                    {((diskUsage.usedSpaceBytes / diskUsage.totalSpaceBytes) * 100).toFixed(1)}%)
                  </div>
                </Tooltip>
              )}

              <ThemeMenuComponent />

              <Dropdown
                menu={{
                  items: [
                    {
                      key: 'profile',
                      label: 'Edit profile',
                      icon: <UserOutlined />,
                      onClick: () => setSelectedTab('profile'),
                    },
                    {
                      key: 'about',
                      label: 'About',
                      icon: <InfoCircleOutlined />,
                      onClick: () => setIsAboutModalOpen(true),
                    },
                    { type: 'divider' },
                    {
                      key: 'logout',
                      label: 'Logout',
                      icon: <LogoutOutlined />,
                      danger: true,
                      onClick: () => {
                        userApi.logout();
                        window.location.reload();
                      },
                    },
                  ],
                }}
                trigger={['click']}
              >
                <Button
                  type={selectedTab === 'profile' ? 'primary' : 'default'}
                  className={
                    selectedTab === 'profile'
                      ? 'border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700'
                      : ''
                  }
                  icon={<UserOutlined />}
                >
                  <span className="truncate max-[560px]:max-w-20">
                    {centralUser?.name || centralUser?.email || 'Profile'}
                  </span>
                  <DownOutlined className="!text-xs" />
                </Button>
              </Dropdown>
            </div>
          </div>
        </DarkChromeProvider>

        {isLoading || isCentralLoading || (IS_CONTROL_PLANE && isSiteLoading) ? (
          <div className="flex items-center justify-center py-2" style={{ height: contentHeight }}>
            <Spin indicator={<LoadingOutlined spin />} size="large" />
          </div>
        ) : (
          <div className="relative flex gap-3">
            <div
              className={`${chromeClass} max-w-[64px] min-w-[64px] overflow-y-auto rounded-2xl border border-gray-200 bg-white py-2 dark:border-gray-700 dark:bg-gray-800`}
              style={{ height: contentHeight }}
            >
              {(() => {
                // Project tabs and instance-wide global tabs, split by a divider.
                type SidebarTab = {
                  text: string;
                  name: TabName;
                  icon: string;
                  selectedIcon: string;
                  onClick: () => void;
                };

                const allProjectTabs: (SidebarTab & { isVisible: boolean })[] = [
                  {
                    text: 'Overview',
                    name: 'overview',
                    icon: '/icons/menu/home-gray.svg',
                    selectedIcon: '/icons/menu/home-white.svg',
                    onClick: () => setSelectedTab('overview'),
                    isVisible: !!selectedProject,
                  },
                  {
                    text: 'Search',
                    name: 'search',
                    icon: '/icons/menu/search-gray.svg',
                    selectedIcon: '/icons/menu/search-white.svg',
                    onClick: () => setSelectedTab('search'),
                    isVisible: true,
                  },
                  {
                    text: 'Traces',
                    name: 'traces',
                    icon: '/icons/menu/traces-gray.svg',
                    selectedIcon: '/icons/menu/traces-white.svg',
                    onClick: () => setSelectedTab('traces'),
                    isVisible: !!selectedProject,
                  },
                  {
                    text: 'Service Map',
                    name: 'service-map',
                    icon: '/icons/menu/service-map-gray.svg',
                    selectedIcon: '/icons/menu/service-map-white.svg',
                    onClick: () => setSelectedTab('service-map'),
                    isVisible: !!selectedProject,
                  },
                  {
                    text: 'Real users',
                    name: 'rum',
                    icon: '/icons/menu/globe-gray.svg',
                    selectedIcon: '/icons/menu/globe-white.svg',
                    onClick: () => setSelectedTab('rum'),
                    isVisible: !!selectedProject,
                  },
                  {
                    text: 'Incidents',
                    name: 'incidents',
                    icon: '/icons/menu/incidents-gray.svg',
                    selectedIcon: '/icons/menu/incidents-white.svg',
                    onClick: () => setSelectedTab('incidents'),
                    isVisible: !!selectedProject,
                  },
                  {
                    text: 'Dashboards',
                    name: 'dashboards',
                    icon: '/icons/menu/dashboard-gray.svg',
                    selectedIcon: '/icons/menu/dashboard-white.svg',
                    onClick: () => setSelectedTab('dashboards'),
                    isVisible: !!selectedProject,
                  },
                  {
                    text: 'Infrastructure',
                    name: 'infrastructure',
                    icon: '/icons/menu/infrastructure-gray.svg',
                    selectedIcon: '/icons/menu/infrastructure-white.svg',
                    onClick: () => setSelectedTab('infrastructure'),
                    isVisible: true,
                  },
                  {
                    text: 'Cost',
                    name: 'cost',
                    icon: '/icons/menu/cost-gray.svg',
                    selectedIcon: '/icons/menu/cost-white.svg',
                    onClick: () => setSelectedTab('cost'),
                    // Cloud connections, and so cost, are kept on the control plane.
                    isVisible: IS_CONTROL_PLANE,
                  },
                  {
                    text: 'Posture',
                    name: 'posture',
                    icon: '/icons/menu/posture-gray.svg',
                    selectedIcon: '/icons/menu/posture-white.svg',
                    onClick: () => setSelectedTab('posture'),
                    isVisible: IS_CONTROL_PLANE,
                  },
                  {
                    text: 'Synthetics',
                    name: 'synthetics',
                    icon: '/icons/menu/synthetics-gray.svg',
                    selectedIcon: '/icons/menu/synthetics-white.svg',
                    onClick: () => setSelectedTab('synthetics'),
                    isVisible: IS_CONTROL_PLANE,
                  },
                  {
                    text: 'Alerts',
                    name: 'alerts',
                    icon: '/icons/menu/alerts-gray.svg',
                    selectedIcon: '/icons/menu/alerts-white.svg',
                    onClick: () => setSelectedTab('alerts'),
                    isVisible: !!selectedProject,
                  },
                  {
                    text: 'AI Observability',
                    name: 'ai-observability',
                    icon: '/icons/menu/ai-gray.svg',
                    selectedIcon: '/icons/menu/ai-white.svg',
                    onClick: () => setSelectedTab('ai-observability'),
                    isVisible: !!selectedProject,
                  },
                  {
                    text: 'Project Settings',
                    name: 'settings',
                    icon: '/icons/menu/global-settings-gray.svg',
                    selectedIcon: '/icons/menu/global-settings-white.svg',
                    onClick: () => setSelectedTab('settings'),
                    isVisible: !!selectedProject,
                  },
                ];
                const projectTabs = allProjectTabs.filter((tab) => tab.isVisible);

                const allGlobalTabs: (SidebarTab & { isVisible: boolean })[] = [
                  {
                    text: 'Obzly Settings',
                    name: 'obzly-settings',
                    icon: '/icons/menu/global-settings-gray.svg',
                    selectedIcon: '/icons/menu/global-settings-white.svg',
                    onClick: () => setSelectedTab('obzly-settings'),
                    isVisible: true,
                  },
                  {
                    text: 'Users',
                    name: 'users',
                    icon: '/icons/menu/user-card-gray.svg',
                    selectedIcon: '/icons/menu/user-card-white.svg',
                    onClick: () => setSelectedTab('users'),
                    isVisible: true,
                  },
                  {
                    text: 'Organizations',
                    name: 'organizations',
                    icon: '/icons/menu/organizations-gray.svg',
                    selectedIcon: '/icons/menu/organizations-white.svg',
                    onClick: () => setSelectedTab('organizations'),
                    isVisible: true,
                  },
                ];
                // Gated on the central role: they manage this deployment, not the Site.
                const globalTabs = allGlobalTabs.filter(
                  (tab) =>
                    tab.isVisible &&
                    (centralUser?.role === UserRole.ADMIN || tab.name === 'organizations'),
                );

                const isActive = (tab: SidebarTab) =>
                  selectedTab === tab.name ||
                  (tab.name === 'settings' && isProjectSettingsTab(selectedTab));

                const renderTab = (tab: SidebarTab) => (
                  <div key={tab.text} className="flex justify-center">
                    <Tooltip title={tab.text} placement="right">
                      <button
                        type="button"
                        aria-label={tab.text}
                        aria-current={isActive(tab) ? 'page' : undefined}
                        className={`focus-visible:outline-accent-500 my-0.5 flex h-[44px] w-[44px] cursor-pointer items-center justify-center rounded-xl border-0 p-0 focus-visible:outline-2 focus-visible:outline-offset-1 ${isActive(tab) ? 'bg-accent-600' : 'hover:bg-accent-50 bg-transparent dark:hover:bg-gray-700'}`}
                        onClick={tab.onClick}
                      >
                        <div className="mb-1">
                          <div className="flex justify-center">
                            <img
                              src={isActive(tab) ? tab.selectedIcon : tab.icon}
                              // The gray icons are drawn for a dark rail; darken them on light.
                              className={isActive(tab) ? '' : 'brightness-50 dark:brightness-100'}
                              width={20}
                              alt=""
                              loading="lazy"
                            />
                          </div>
                        </div>
                      </button>
                    </Tooltip>
                  </div>
                );

                return (
                  <>
                    {projectTabs.map(renderTab)}
                    {projectTabs.length > 0 && globalTabs.length > 0 && (
                      <div className="mx-2 my-2 border-t border-gray-200 dark:border-gray-700" />
                    )}
                    {globalTabs.map(renderTab)}
                  </>
                );
              })()}
            </div>

            {selectedTab === 'profile' && <ProfileComponent contentHeight={contentHeight} />}

            {selectedTab === 'obzly-settings' && (
              <SettingsComponent contentHeight={contentHeight} />
            )}

            {selectedTab === 'users' && (
              <UsersComponent contentHeight={contentHeight} currentUserId={user?.id} />
            )}

            {selectedTab === 'synthetics' && IS_CONTROL_PLANE && (
              <SyntheticsComponent
                contentHeight={contentHeight}
                canManage={centralUser?.role === UserRole.ADMIN}
                initialMonitorId={openMonitorId}
              />
            )}
            {selectedTab === 'infrastructure' && (
              <InfrastructureComponent
                contentHeight={contentHeight}
                multiSite={IS_CONTROL_PLANE}
                onManageCloud={
                  centralUser?.role === UserRole.ADMIN
                    ? () => {
                        rememberSettingsTab('cloud');
                        setSelectedTab('obzly-settings');
                      }
                    : undefined
                }
                onNavigate={openFromInventory}
              />
            )}
            {selectedTab === 'cost' && IS_CONTROL_PLANE && (
              <CostComponent
                contentHeight={contentHeight}
                onOpenPosture={(view) => {
                  setSelectedTab('posture');
                  setPostureView(view);
                }}
                onManageCloud={
                  centralUser?.role === UserRole.ADMIN
                    ? () => {
                        rememberSettingsTab('cloud');
                        setSelectedTab('obzly-settings');
                      }
                    : undefined
                }
              />
            )}
            {selectedTab === 'posture' && IS_CONTROL_PLANE && (
              <PostureComponent
                contentHeight={contentHeight}
                initialView={postureView}
                onManageCloud={
                  centralUser?.role === UserRole.ADMIN
                    ? () => {
                        rememberSettingsTab('cloud');
                        setSelectedTab('obzly-settings');
                      }
                    : undefined
                }
              />
            )}
            {selectedTab === 'organizations' && (
              <OrganizationsComponent
                contentHeight={contentHeight}
                isAdmin={centralUser?.role === UserRole.ADMIN}
              />
            )}

            {IS_CONTROL_PLANE &&
            selectedSite &&
            siteLoadError &&
            isProjectScopedTab(selectedTab) ? (
              <div
                className="flex grow flex-col items-center justify-center gap-3 rounded pl-5 text-center"
                style={{ height: contentHeight }}
              >
                <div className="text-lg font-semibold">
                  Couldn&apos;t open site &quot;{selectedSite.name}&quot;
                </div>
                <div className="max-w-lg text-gray-500 dark:text-gray-300">{siteLoadError}</div>
                <Button
                  type="primary"
                  size="large"
                  onClick={() => loadData()}
                  className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700"
                >
                  Retry
                </Button>
              </div>
            ) : IS_CONTROL_PLANE && !selectedSite && isProjectScopedTab(selectedTab) ? (
              // No reachable Site: "Create project" would have nowhere to create it.
              <div
                className="flex grow flex-col items-center justify-center gap-3 rounded pl-5 text-center"
                style={{ height: contentHeight }}
              >
                <div className="text-lg font-semibold">No Site to show yet</div>
                {centralUser?.role === UserRole.ADMIN ? (
                  <>
                    <div className="max-w-md text-gray-500 dark:text-gray-300">
                      Register a Site and grant yourself access to it - then pick it in the top bar.
                    </div>
                    <Button
                      type="primary"
                      size="large"
                      onClick={() => {
                        rememberSettingsTab('sites');
                        setSelectedTab('obzly-settings');
                      }}
                      className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700"
                    >
                      Open Sites
                    </Button>
                  </>
                ) : (
                  <div className="max-w-md text-gray-500 dark:text-gray-300">
                    You don&apos;t have access to any Site yet - ask an administrator to grant you
                    one.
                  </div>
                )}
              </div>
            ) : !selectedProject &&
              projects.every((project) => project.isSystem) &&
              isProjectScopedTab(selectedTab) ? (
              <div
                className="flex grow items-center justify-center rounded pl-5"
                style={{ height: contentHeight }}
              >
                <Button
                  type="primary"
                  size="large"
                  onClick={handleCreateProject}
                  className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700"
                >
                  Create project
                </Button>
              </div>
            ) : (
              <>
                {isProjectSettingsTab(selectedTab) && selectedProject && user && (
                  <ProjectSettingsGroupComponent
                    projectResponse={selectedProject}
                    contentHeight={contentHeight}
                    user={user}
                    initialSection={selectedTab}
                    onSectionChange={setSelectedTab}
                    onOpenRealUsers={() => setSelectedTab('rum')}
                    site={selectedSite}
                    isCentralAdmin={centralUser?.role === UserRole.ADMIN}
                    rumHost={globalSettings?.rumPublicHost}
                  />
                )}
                {selectedTab === 'overview' && selectedProject && user && (
                  <OverviewComponent
                    projectId={selectedProject.id}
                    projectName={selectedProject.name}
                    siteId={selectedSite?.id ?? ''}
                    userRole={user?.role}
                    contentHeight={contentHeight}
                    onNavigate={(target, options) => {
                      if (options?.serviceName) setTracesServiceFilter(options.serviceName);
                      setSelectedTab(target);
                    }}
                  />
                )}
                {selectedTab === 'search' && selectedProject && user && (
                  <QueryComponentComponent
                    projectId={selectedProject.id}
                    contentHeight={contentHeight}
                    user={user}
                    initialSearch={
                      selectedProject.id === INITIAL_LINK?.projectId ? linkSearch : undefined
                    }
                    onOpenTrace={(traceId, at) => {
                      setTracesOpenTrace({ traceId, at });
                      setSelectedTab('traces');
                    }}
                    canManage={canManageProject}
                    onCreateAlert={(draft) => {
                      setAlertRuleDraft(draft);
                      setSelectedTab('alerts');
                    }}
                    onOpenInfrastructure={() => setSelectedTab('infrastructure')}
                  />
                )}
                {selectedTab === 'traces' && selectedProject && user && (
                  <TracesComponent
                    projectId={selectedProject.id}
                    contentHeight={contentHeight}
                    initialServiceName={tracesServiceFilter}
                    initialTrace={tracesOpenTrace}
                  />
                )}
                {selectedTab === 'service-map' && selectedProject && user && (
                  <ServiceMapComponent
                    projectId={selectedProject.id}
                    contentHeight={contentHeight}
                    onViewTraces={(serviceName) => {
                      setTracesServiceFilter(serviceName);
                      setSelectedTab('traces');
                    }}
                  />
                )}
                {selectedTab === 'rum' && selectedProject && user && (
                  <RumComponent
                    key={selectedProject.id}
                    projectId={selectedProject.id}
                    contentHeight={contentHeight}
                    rumHost={globalSettings?.rumPublicHost}
                    initialView={
                      selectedProject.id === INITIAL_LINK?.projectId ? linkRum : undefined
                    }
                    onOpenTrace={(traceId, at) => {
                      setTracesOpenTrace({ traceId, at });
                      setSelectedTab('traces');
                    }}
                    onManageSites={
                      centralUser?.role === UserRole.ADMIN
                        ? () => {
                            rememberSettingsTab('sites');
                            setSelectedTab('obzly-settings');
                          }
                        : undefined
                    }
                  />
                )}
                {selectedTab === 'incidents' && selectedProject && user && (
                  <SessionsListComponent
                    projectId={selectedProject.id}
                    contentHeight={contentHeight}
                    initialSessionId={
                      selectedProject.id === INITIAL_LINK?.projectId ? linkSessionId : undefined
                    }
                    // Monitors live on the control plane; a Site has no Synthetics tab.
                    onOpenMonitor={
                      IS_CONTROL_PLANE
                        ? (monitorId) =>
                            confirmLeave(() => {
                              setOpenMonitorId(monitorId);
                              setTab('synthetics');
                            })
                        : undefined
                    }
                    canManageNotifications={
                      user.role === UserRole.ADMIN ||
                      selectedProject.userRole === ProjectRole.OWNER ||
                      selectedProject.userRole === ProjectRole.ADMIN
                    }
                  />
                )}
                {selectedTab === 'dashboards' && selectedProject && user && (
                  <DashboardsComponent
                    projectId={selectedProject.id}
                    contentHeight={contentHeight}
                    userRole={selectedProject.userRole}
                    initialDashboardId={
                      selectedProject.id === INITIAL_LINK?.projectId ? linkDashboardId : undefined
                    }
                  />
                )}
                {selectedTab === 'alerts' && selectedProject && user && (
                  <AlertsComponent
                    projectId={selectedProject.id}
                    contentHeight={contentHeight}
                    canManageRules={canManageProject}
                    canManageChannels={
                      user.role === UserRole.ADMIN || selectedProject.userRole === ProjectRole.OWNER
                    }
                    canSilence={
                      user.role === UserRole.ADMIN ||
                      selectedProject.userRole !== ProjectRole.VIEWER
                    }
                    onManageChannels={
                      centralUser?.role === UserRole.ADMIN
                        ? () => {
                            rememberSettingsTab('notifications');
                            setSelectedTab('obzly-settings');
                          }
                        : undefined
                    }
                    initialRuleDraft={alertRuleDraft}
                  />
                )}
                {selectedTab === 'ai-observability' && selectedProject && user && (
                  <AiObservabilityComponent
                    projectId={selectedProject.id}
                    contentHeight={contentHeight}
                    onOpenDataSources={() => setSelectedTab('data-sources')}
                    onOpenTrace={(traceId, at) => {
                      setTracesOpenTrace({ traceId, at });
                      setSelectedTab('traces');
                    }}
                    canManage={
                      user.role === UserRole.ADMIN ||
                      selectedProject.userRole === ProjectRole.OWNER ||
                      selectedProject.userRole === ProjectRole.ADMIN
                    }
                    isAdmin={centralUser?.role === UserRole.ADMIN}
                    onCreateAlert={(draft) => {
                      setAlertRuleDraft(draft);
                      setSelectedTab('alerts');
                    }}
                  />
                )}
              </>
            )}
          </div>
        )}

        {showCreateProjectDialog && user && globalSettings && (
          <CreateProjectDialogComponent
            user={user}
            globalSettings={globalSettings}
            onClose={() => setShowCreateProjectDialog(false)}
            onProjectCreated={handleProjectCreated}
          />
        )}

        <Modal
          title="About Obzly"
          open={isAboutModalOpen}
          onCancel={() => setIsAboutModalOpen(false)}
          footer={null}
        >
          <div className="space-y-3">
            <div className="flex items-center gap-3">
              <img className="h-[40px] w-[40px]" src="/logo.svg" />
              <div>
                <div className="text-lg font-bold">Obzly</div>
                <div className="text-sm text-gray-500 dark:text-gray-300">
                  Version {APP_VERSION}
                </div>
              </div>
            </div>

            <div className="text-sm text-gray-600 dark:text-gray-300">
              Self-hosted observability platform for logs, traces, metrics, and dashboards.
            </div>

            <a
              href={WEBSITE_URL}
              target="_blank"
              rel="noreferrer"
              className="text-accent-600 text-sm hover:underline"
            >
              {WEBSITE_URL}
            </a>
          </div>
        </Modal>
      </div>
    </>
  );
};
