import {
  AppstoreAddOutlined,
  CodeOutlined,
  DownOutlined,
  DownloadOutlined,
  EditOutlined,
  ExportOutlined,
  FolderOutlined,
  FullscreenExitOutlined,
  FullscreenOutlined,
  FunctionOutlined,
  HomeOutlined,
  PlusOutlined,
  PrinterOutlined,
  PushpinFilled,
  PushpinOutlined,
  ReloadOutlined,
  RocketOutlined,
  SettingOutlined,
  ThunderboltOutlined,
} from '@ant-design/icons';
import {
  App,
  Breadcrumb,
  Button,
  Dropdown,
  Empty,
  Input,
  Modal,
  Popconfirm,
  Select,
  Spin,
  Tooltip,
} from 'antd';
import React, { useEffect, useRef, useState } from 'react';

import {
  AUTO_REFRESH_OPTIONS,
  type AutoRefreshIntervalMs,
  type Dashboard,
  type DashboardSummary,
  type Folder,
  type Panel,
  type PanelType,
  type Tab,
  type Variable,
  dashboardApi,
} from '../../../entity/dashboards';
import { ProjectRole } from '../../../entity/users';
import { downloadText, useVisibleInterval } from '../../../shared/lib';
import { lazyComponent } from '../../../shared/ui/lazyComponent';
import { Card } from '../../../shared/ui/v2';
import { type TimeRange, TimeRangePickerComponent } from '../../query';
import { type WafService, awsWafTabs, awsWafVariables } from '../lib/awsWafTemplate';
import { dashboardExportFileName, dashboardExportJSON } from '../lib/dashboardExport';
import { type DashboardFilters, EMPTY_FILTERS } from '../lib/dashboardFilters';
import { type DashboardTemplate, dashboardTemplates } from '../lib/dashboardTemplates';
import { PANEL_TYPE_OPTIONS } from '../lib/panelDescription';
import { DashboardFilterBarComponent } from './DashboardFilterBarComponent';
import { DashboardGridComponent } from './DashboardGridComponent';
import { FolderManagerModalComponent } from './FolderManagerModalComponent';
import { TabBarComponent } from './TabBarComponent';
import { VariableBarComponent } from './VariableBarComponent';
import { VariableEditorModalComponent } from './VariableEditorModalComponent';

// Editors load when opened: viewing a dashboard needs neither.
const ImportDashboardModalComponent = lazyComponent(
  () => import('./ImportDashboardModalComponent'),
  'ImportDashboardModalComponent',
  { fallback: null },
);
const AwsWafPresetModalComponent = lazyComponent(
  () => import('./AwsWafPresetModalComponent'),
  'AwsWafPresetModalComponent',
  { fallback: null },
);
const PanelEditModalComponent = lazyComponent(
  () => import('./PanelEditModalComponent'),
  'PanelEditModalComponent',
  { fallback: null },
);

const newTab = (title: string): Tab => ({ id: crypto.randomUUID(), title, panels: [] });

// The list holds summaries; the open dashboard gets its tabs and variables from
// its own GET.
type ListedDashboard = DashboardSummary & Partial<Pick<Dashboard, 'tabs' | 'variables'>>;

const isLoaded = (dashboard: ListedDashboard | undefined): dashboard is Dashboard =>
  !!dashboard?.tabs && !!dashboard.variables;

// "Unfiled only": a Select value can't otherwise be told apart from undefined
// (no filter).
const UNFILED = '__unfiled__';

interface Props {
  projectId: string;
  contentHeight: number;
  // undefined counts as "can write" (the backend lets every role but viewer
  // write), so controls don't vanish while the role loads.
  userRole?: ProjectRole;
  /** Opens this dashboard (from a link) instead of the first. */
  initialDashboardId?: string;
}

export const DashboardsComponent = ({
  projectId,
  contentHeight,
  userRole,
  initialDashboardId,
}: Props): React.JSX.Element => {
  const { message } = App.useApp();
  const canWrite = userRole !== ProjectRole.VIEWER;

  const [dashboards, setDashboards] = useState<ListedDashboard[]>([]);
  const [selectedID, setSelectedID] = useState<string | undefined>(undefined);
  const [isLoading, setIsLoading] = useState(true);
  const [isEditing, setIsEditing] = useState(false);
  const [editingPanel, setEditingPanel] = useState<Panel | null | 'new'>(null);
  const [newPanelType, setNewPanelType] = useState<PanelType | undefined>(undefined);
  const [showImportModal, setShowImportModal] = useState(false);
  const [wafTemplate, setWafTemplate] = useState<DashboardTemplate | null>(null);
  const [timeRange, setTimeRange] = useState<TimeRange | null>(null);
  const [refreshToken, setRefreshToken] = useState(0);
  const [filters, setFilters] = useState<DashboardFilters>(EMPTY_FILTERS);
  const [autoRefreshMs, setAutoRefreshMs] = useState<AutoRefreshIntervalMs>(0);
  const [isFullscreen, setIsFullscreen] = useState(false);
  const [showJsonModal, setShowJsonModal] = useState(false);
  const [showVariableEditor, setShowVariableEditor] = useState(false);
  const [variableValues, setVariableValues] = useState<Record<string, string>>({});
  const [activeTabId, setActiveTabId] = useState<string | undefined>(undefined);
  const [folders, setFolders] = useState<Folder[]>([]);
  const [currentFolderId, setCurrentFolderId] = useState<string | undefined>(undefined);
  const [showFolderManager, setShowFolderManager] = useState(false);
  const containerRef = useRef<HTMLDivElement>(null);

  const listed = dashboards.find((d) => d.id === selectedID);
  const selected = isLoaded(listed) ? listed : undefined;
  const activeTab = selected?.tabs.find((t) => t.id === activeTabId) ?? selected?.tabs[0];
  const currentFolder = folders.find((f) => f.id === currentFolderId);
  const overviewLabel = dashboards.some((d) => d.isAutoGenerated)
    ? 'Regenerate overview'
    : 'Generate overview';

  const visibleDashboards =
    currentFolderId === undefined
      ? dashboards
      : currentFolderId === UNFILED
        ? dashboards.filter((d) => !d.folderId)
        : dashboards.filter((d) => d.folderId === currentFolderId);

  // Reset variables and tab when the selected dashboard changes.
  useEffect(() => {
    const defaults: Record<string, string> = {};
    for (const variable of selected?.variables ?? []) {
      if (variable.defaultValue) defaults[variable.key] = variable.defaultValue;
    }
    setVariableValues(defaults);
    setActiveTabId(selected?.tabs[0]?.id);
  }, [selectedID, !!selected]);

  // A dashboard picked from the list loads whole on open.
  useEffect(() => {
    if (!listed || selected) return;
    let cancelled = false;
    dashboardApi
      .get(projectId, listed.id)
      .then((dashboard) => {
        if (cancelled) return;
        setDashboards((prev) =>
          prev.map((d) => (d.id === dashboard.id ? { ...d, ...dashboard } : d)),
        );
      })
      .catch((e) => {
        if (!cancelled) message.error((e as Error).message);
      });
    return () => {
      cancelled = true;
    };
  }, [projectId, listed?.id, !!selected]);

  // Paused in a hidden browser tab; one refresh when it's shown again.
  useVisibleInterval(() => setRefreshToken((v) => v + 1), autoRefreshMs, autoRefreshMs > 0);

  // Esc exits fullscreen without the toolbar button, so follow the browser's state.
  useEffect(() => {
    const onChange = () => setIsFullscreen(document.fullscreenElement === containerRef.current);
    document.addEventListener('fullscreenchange', onChange);
    return () => document.removeEventListener('fullscreenchange', onChange);
  }, []);

  const toggleFullscreen = () => {
    if (document.fullscreenElement) {
      document.exitFullscreen();
    } else {
      containerRef.current?.requestFullscreen();
    }
  };

  const handleTogglePinned = async (dashboard: Dashboard) => {
    const nextPinned = !dashboard.isPinned;
    setDashboards((prev) =>
      prev.map((d) => (d.id === dashboard.id ? { ...d, isPinned: nextPinned } : d)),
    );
    try {
      await dashboardApi.setPinned(projectId, dashboard.id, nextPinned);
      loadDashboards(dashboard.id);
    } catch (e) {
      message.error((e as Error).message);
      loadDashboards(dashboard.id);
    }
  };

  const handleToggleKeepWarm = async (dashboard: Dashboard) => {
    const keepWarm = !dashboard.keepWarm;
    setDashboards((prev) => prev.map((d) => (d.id === dashboard.id ? { ...d, keepWarm } : d)));
    try {
      await dashboardApi.setKeepWarm(projectId, dashboard.id, keepWarm);
      message.success(
        keepWarm
          ? 'Kept fast: each hour of the last day is computed as it ends'
          : 'No longer kept fast',
      );
      loadDashboards(dashboard.id);
    } catch (e) {
      message.error((e as Error).message);
      loadDashboards(dashboard.id);
    }
  };

  const loadDashboards = async (selectIDAfterLoad?: string) => {
    setIsLoading(true);
    try {
      const response = await dashboardApi.list(projectId);
      const nextSelected =
        response.dashboards.find((d) => d.id === selectIDAfterLoad) ??
        response.dashboards.find((d) => d.id === selectedID) ??
        response.dashboards[0];
      // The open dashboard is read again with the list, so a reload shows
      // what the server has.
      const detail = nextSelected ? await dashboardApi.get(projectId, nextSelected.id) : undefined;
      setDashboards(
        response.dashboards.map((d): ListedDashboard => (d.id === detail?.id ? detail : d)),
      );
      setSelectedID(nextSelected?.id);
    } catch (e) {
      message.error((e as Error).message);
    } finally {
      setIsLoading(false);
    }
  };

  const loadFolders = async () => {
    try {
      const response = await dashboardApi.listFolders(projectId);
      setFolders(response.folders);
    } catch (e) {
      message.error((e as Error).message);
    }
  };

  useEffect(() => {
    loadDashboards(initialDashboardId);
    loadFolders();
    setIsEditing(false);
    setCurrentFolderId(undefined);
  }, [projectId]);

  const handleSetFolder = async (dashboard: Dashboard, folderId: string | undefined) => {
    setDashboards((prev) => prev.map((d) => (d.id === dashboard.id ? { ...d, folderId } : d)));
    try {
      await dashboardApi.setFolder(projectId, dashboard.id, folderId ?? null);
    } catch (e) {
      message.error((e as Error).message);
      loadDashboards();
    }
  };

  const persistTabs = async (dashboard: Dashboard, tabs: Tab[]) => {
    setDashboards((prev) => prev.map((d) => (d.id === dashboard.id ? { ...d, tabs } : d)));
    try {
      await dashboardApi.update(projectId, dashboard.id, {
        title: dashboard.title,
        description: dashboard.description,
        tabs,
        variables: dashboard.variables,
      });
    } catch (e) {
      message.error((e as Error).message);
      loadDashboards();
    }
  };

  const persistTabPanels = (dashboard: Dashboard, tabId: string, panels: Panel[]) =>
    persistTabs(
      dashboard,
      dashboard.tabs.map((t) => (t.id === tabId ? { ...t, panels } : t)),
    );

  const handleAddTab = () => {
    if (!selected) return;
    const tab = newTab(`Tab ${selected.tabs.length + 1}`);
    setActiveTabId(tab.id);
    persistTabs(selected, [...selected.tabs, tab]);
  };

  const handleRenameTab = (tabId: string, title: string) => {
    if (!selected) return;
    persistTabs(
      selected,
      selected.tabs.map((t) => (t.id === tabId ? { ...t, title } : t)),
    );
  };

  const handleDeleteTab = (tabId: string) => {
    if (!selected || selected.tabs.length <= 1) return;
    const remaining = selected.tabs.filter((t) => t.id !== tabId);
    if (activeTabId === tabId) setActiveTabId(remaining[0]?.id);
    persistTabs(selected, remaining);
  };

  const handleSaveVariables = async (variables: Variable[]) => {
    if (!selected) return;
    setShowVariableEditor(false);
    setDashboards((prev) => prev.map((d) => (d.id === selected.id ? { ...d, variables } : d)));
    try {
      await dashboardApi.update(projectId, selected.id, {
        title: selected.title,
        description: selected.description,
        tabs: selected.tabs,
        variables,
      });
      message.success('Variables saved');
    } catch (e) {
      message.error((e as Error).message);
      loadDashboards();
    }
  };

  const handleCreateDashboard = async () => {
    try {
      const dashboard = await dashboardApi.create(projectId, { title: 'New dashboard' });
      await loadDashboards(dashboard.id);
      setIsEditing(true);
    } catch (e) {
      message.error((e as Error).message);
    }
  };

  const handleGenerateOverview = async () => {
    try {
      const dashboard = await dashboardApi.generateOverview(projectId);
      await loadDashboards(dashboard.id);
      message.success('Overview dashboard generated');
    } catch (e) {
      message.error((e as Error).message);
    }
  };

  const createFromTemplate = async (
    template: DashboardTemplate,
    { title, tabs, variables }: { title: string; tabs: Tab[]; variables?: Variable[] },
  ) => {
    const dashboard = await dashboardApi.create(projectId, {
      title,
      description: template.description,
      tabs,
      variables,
    });
    if (template.keepWarm) {
      try {
        await dashboardApi.setKeepWarm(projectId, dashboard.id, true);
      } catch (e) {
        // The dashboard exists by now: failing here would have it created twice.
        message.warning(`Keep fast could not be turned on: ${(e as Error).message}`);
      }
    }
    await loadDashboards(dashboard.id);
    message.success(`"${title}" dashboard created`);
  };

  const handleCreateFromTemplate = async (template: DashboardTemplate) => {
    if (template.asksForWafService) {
      setWafTemplate(template);
      return;
    }
    try {
      await createFromTemplate(template, {
        title: template.title,
        tabs: template.buildTabs(),
        variables: template.variables,
      });
    } catch (e) {
      message.error((e as Error).message);
    }
  };

  const handleCreateWafDashboard = async (
    template: DashboardTemplate,
    { service, title }: { service: WafService; title: string },
  ) => {
    try {
      try {
        await createFromTemplate(template, {
          title,
          tabs: awsWafTabs({ service }),
          variables: awsWafVariables(service),
        });
      } catch (e) {
        // A Site before v1.3.11 refuses the variable: the rest of the dashboard works there.
        if (!/invalid variable source/.test((e as Error).message)) throw e;
        await createFromTemplate(template, {
          title,
          tabs: awsWafTabs({ service, webAclVariable: false }),
        });
        message.info(
          'This Site runs an older Obzly, so the dashboard has no web ACL dropdown. Upgrade the Site and create the preset again to get it.',
          8,
        );
      }
      setWafTemplate(null);
    } catch (e) {
      message.error((e as Error).message);
    }
  };

  const handleExport = (dashboard: Dashboard) => {
    downloadText(
      dashboardExportFileName(dashboard.title),
      dashboardExportJSON(dashboard),
      'application/json',
    );
  };

  const handleDeleteDashboard = async () => {
    if (!selected) return;
    try {
      await dashboardApi.remove(projectId, selected.id);
      setIsEditing(false);
      await loadDashboards();
    } catch (e) {
      message.error((e as Error).message);
    }
  };

  const handleRenameDashboard = async (title: string) => {
    if (!selected || !title.trim() || title === selected.title) return;
    const updatedDashboard = { ...selected, title };
    setDashboards((prev) => prev.map((d) => (d.id === selected.id ? updatedDashboard : d)));
    try {
      await dashboardApi.update(projectId, selected.id, {
        title,
        description: selected.description,
        tabs: selected.tabs,
        variables: selected.variables,
      });
    } catch (e) {
      message.error((e as Error).message);
      loadDashboards();
    }
  };

  const handleSavePanel = (panel: Panel) => {
    if (!selected || !activeTab) return;
    const exists = activeTab.panels.some((p) => p.id === panel.id);
    const panels = exists
      ? activeTab.panels.map((p) => (p.id === panel.id ? panel : p))
      : [...activeTab.panels, panel];
    setEditingPanel(null);
    persistTabPanels(selected, activeTab.id, panels);
  };

  const handleDeletePanel = (panelId: string) => {
    if (!selected || !activeTab) return;
    persistTabPanels(
      selected,
      activeTab.id,
      activeTab.panels.filter((p) => p.id !== panelId),
    );
  };

  const openNewPanel = (type?: PanelType) => {
    setNewPanelType(type);
    setEditingPanel('new');
  };

  const handleImported = async (dashboard: Dashboard) => {
    setShowImportModal(false);
    await loadDashboards(dashboard.id);
    message.success('Dashboard imported');
  };

  if (isLoading) {
    return (
      <div className="flex grow items-center justify-center" style={{ height: contentHeight }}>
        <Spin size="large" />
      </div>
    );
  }

  return (
    <div
      ref={containerRef}
      className="flex grow flex-col gap-4 overflow-auto rounded-2xl border border-gray-200 bg-white p-5 dark:border-gray-700 dark:bg-gray-800"
      style={{ height: contentHeight }}
    >
      <Breadcrumb
        className="text-sm"
        items={[
          {
            title: (
              <button
                type="button"
                className="text-accent-600 dark:text-accent-400 flex cursor-pointer items-center gap-1.5"
                onClick={() => setCurrentFolderId(undefined)}
              >
                <HomeOutlined /> Dashboards
              </button>
            ),
          },
          ...(currentFolder
            ? [{ title: currentFolder.title }]
            : currentFolderId === UNFILED
              ? [{ title: 'Unfiled' }]
              : []),
        ]}
      />

      <section
        aria-label="Dashboard toolbar"
        className="flex flex-wrap items-center gap-2 rounded-2xl border border-gray-200 bg-gray-50 px-3.5 py-3 dark:border-gray-700 dark:bg-gray-900/40"
      >
        {dashboards.length > 0 ? (
          <Select
            size="small"
            value={visibleDashboards.some((d) => d.id === selectedID) ? selectedID : undefined}
            onChange={(id) => {
              setSelectedID(id);
              setIsEditing(false);
              setFilters(EMPTY_FILTERS);
            }}
            className="w-56"
            placeholder="Dashboard"
            aria-label="Dashboard"
            options={visibleDashboards.map((d) => ({
              value: d.id,
              label: `${d.isPinned ? '\u{1F4CC} ' : ''}${d.title}${d.isAutoGenerated ? ' (auto)' : ''}`,
            }))}
          />
        ) : (
          <span className="px-1.5 text-sm text-gray-500 dark:text-gray-300">No dashboards yet</span>
        )}

        <Select
          size="small"
          value={currentFolderId ?? ''}
          onChange={(v) => setCurrentFolderId(v === '' ? undefined : v)}
          className="w-32"
          aria-label="Folder"
          options={[
            { value: '', label: 'All folders' },
            { value: UNFILED, label: 'Unfiled' },
            ...folders.map((f) => ({ value: f.id, label: f.title })),
          ]}
        />
        {canWrite && (
          <Tooltip title="Manage folders">
            <Button
              size="small"
              icon={<SettingOutlined />}
              aria-label="Manage folders"
              onClick={() => setShowFolderManager(true)}
            />
          </Tooltip>
        )}

        <TimeRangePickerComponent compact size="middle" onChange={setTimeRange} />

        <Tooltip title="Refresh">
          <Button
            size="small"
            icon={<ReloadOutlined />}
            aria-label="Refresh"
            onClick={() => setRefreshToken((v) => v + 1)}
          />
        </Tooltip>

        <Select
          size="small"
          value={autoRefreshMs}
          onChange={setAutoRefreshMs}
          className="w-20"
          title="Auto refresh"
          aria-label="Auto refresh"
          options={AUTO_REFRESH_OPTIONS}
        />

        {selected && canWrite && (
          <Tooltip title={selected.isPinned ? 'Unpin dashboard' : 'Pin dashboard'}>
            <Button
              size="small"
              icon={selected.isPinned ? <PushpinFilled /> : <PushpinOutlined />}
              aria-label={selected.isPinned ? 'Unpin dashboard' : 'Pin dashboard'}
              aria-pressed={selected.isPinned}
              className={selected.isPinned ? 'text-accent-600 dark:text-accent-400' : ''}
              onClick={() => handleTogglePinned(selected)}
            />
          </Tooltip>
        )}
        {selected && canWrite && (
          <Tooltip
            title={
              selected.keepWarm
                ? 'Kept fast: the Site computes the logs panels for each hour as it ends, so the last day opens from the cache. Click to stop.'
                : "Keep fast: have the Site compute the logs panels for each hour as it ends, so the last day opens from the cache. Other panels are refreshed every 5 minutes, quickest first, within 2.5 minutes shared by all of the Site's kept-fast dashboards; the rest run when opened. Uses some background work."
            }
          >
            <Button
              size="small"
              icon={<RocketOutlined />}
              aria-label={selected.keepWarm ? 'Stop keeping fast' : 'Keep fast'}
              aria-pressed={!!selected.keepWarm}
              className={selected.keepWarm ? 'text-accent-600 dark:text-accent-400' : ''}
              onClick={() => handleToggleKeepWarm(selected)}
            />
          </Tooltip>
        )}
        {selected && (
          <Tooltip title="Export: download as JSON, to import into another project or Obzly">
            <Button
              size="small"
              icon={<ExportOutlined />}
              aria-label="Export"
              onClick={() => handleExport(selected)}
            />
          </Tooltip>
        )}
        {selected && (
          <Tooltip title="View as JSON">
            <Button
              size="small"
              icon={<CodeOutlined />}
              aria-label="View as JSON"
              onClick={() => setShowJsonModal(true)}
            />
          </Tooltip>
        )}
        <Tooltip title="Print">
          <Button
            size="small"
            icon={<PrinterOutlined />}
            aria-label="Print"
            onClick={() => window.print()}
          />
        </Tooltip>
        <Tooltip title={isFullscreen ? 'Exit fullscreen' : 'Fullscreen'}>
          <Button
            size="small"
            icon={isFullscreen ? <FullscreenExitOutlined /> : <FullscreenOutlined />}
            aria-label={isFullscreen ? 'Exit fullscreen' : 'Fullscreen'}
            onClick={toggleFullscreen}
          />
        </Tooltip>

        {canWrite && (
          <>
            <span className="flex-1" />
            <Tooltip title="New dashboard">
              <Button size="small" icon={<PlusOutlined />} onClick={handleCreateDashboard}>
                New dashboard
              </Button>
            </Tooltip>
            <Tooltip title={overviewLabel}>
              <Button size="small" icon={<ThunderboltOutlined />} onClick={handleGenerateOverview}>
                {overviewLabel}
              </Button>
            </Tooltip>
            <Dropdown
              menu={{
                items: dashboardTemplates.map((t) => ({
                  key: t.key,
                  label: t.title,
                  title: t.description,
                  onClick: () => handleCreateFromTemplate(t),
                })),
              }}
            >
              <Tooltip title="Dashboard Presets">
                <Button size="small" icon={<AppstoreAddOutlined />}>
                  Dashboard Presets <DownOutlined className="text-[10px]" />
                </Button>
              </Tooltip>
            </Dropdown>
            <Tooltip title="Import">
              <Button
                size="small"
                icon={<DownloadOutlined />}
                onClick={() => setShowImportModal(true)}
              >
                Import
              </Button>
            </Tooltip>
          </>
        )}
      </section>

      {listed && !selected && (
        <div className="flex grow items-center justify-center py-10">
          <Spin />
        </div>
      )}

      {!listed && (
        <Card className="items-center py-10 text-center">
          <Empty description="No dashboards yet - create a blank one, generate the auto Overview, or import a dashboard exported from Obzly, Grafana or OpenObserve." />
        </Card>
      )}

      {selected && timeRange && (
        <>
          <div className="flex flex-wrap items-center gap-2.5">
            {isEditing ? (
              <Input
                value={selected.title}
                aria-label="Dashboard title"
                onChange={(e) =>
                  setDashboards((prev) =>
                    prev.map((d) => (d.id === selected.id ? { ...d, title: e.target.value } : d)),
                  )
                }
                onBlur={(e) => handleRenameDashboard(e.target.value)}
                className="max-w-full min-w-60 flex-[1_1_240px] text-lg font-semibold"
              />
            ) : (
              <h2 className="m-0 min-w-60 flex-[1_1_240px] text-[22px] font-semibold text-gray-900 dark:text-gray-50">
                {selected.title}
              </h2>
            )}

            {canWrite && (
              <Button
                type={isEditing ? 'primary' : 'default'}
                icon={<EditOutlined />}
                aria-pressed={isEditing}
                onClick={() => setIsEditing((v) => !v)}
                className={
                  isEditing
                    ? 'border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700'
                    : ''
                }
              >
                {isEditing ? 'Done editing' : 'Edit'}
              </Button>
            )}

            {isEditing && (
              <>
                <Button
                  icon={<PlusOutlined />}
                  onClick={() => openNewPanel()}
                  className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700 text-white"
                >
                  Add panel
                </Button>
                <Button icon={<FunctionOutlined />} onClick={() => setShowVariableEditor(true)}>
                  Variables
                </Button>
                <Select
                  className="w-40"
                  prefix={<FolderOutlined />}
                  placeholder="Unfiled"
                  aria-label="Folder for this dashboard"
                  allowClear
                  value={selected.folderId}
                  onChange={(folderId) => handleSetFolder(selected, folderId)}
                  options={folders.map((f) => ({ value: f.id, label: f.title }))}
                />
                <Popconfirm title="Delete this dashboard?" onConfirm={handleDeleteDashboard}>
                  <Button danger>Delete dashboard</Button>
                </Popconfirm>
              </>
            )}
          </div>

          <VariableBarComponent
            projectId={projectId}
            variables={selected.variables}
            timeRange={timeRange}
            values={variableValues}
            onChange={setVariableValues}
          />

          <DashboardFilterBarComponent
            projectId={projectId}
            filters={filters}
            onChange={setFilters}
          />

          <TabBarComponent
            tabs={selected.tabs}
            activeTabId={activeTab?.id ?? ''}
            isEditing={isEditing}
            onChangeActiveTab={setActiveTabId}
            onAddTab={handleAddTab}
            onRenameTab={handleRenameTab}
            onDeleteTab={handleDeleteTab}
          />

          {isEditing && activeTab && (
            <Card
              title="Add a widget"
              subtitle='Pick a kind to open "Add panel" with it chosen; drag and resize afterwards'
              className="border-accent-500/60 dark:border-accent-400/40 border-dashed"
            >
              <div className="grid [grid-template-columns:repeat(auto-fit,minmax(150px,1fr))] gap-2.5">
                {PANEL_TYPE_OPTIONS.map((kind) => (
                  <button
                    key={kind.value}
                    type="button"
                    onClick={() => openNewPanel(kind.value)}
                    className="hover:border-accent-500/60 flex min-h-[64px] cursor-pointer flex-col items-start gap-1 rounded-xl border border-gray-200 bg-white p-3 text-left dark:border-gray-700 dark:bg-gray-800"
                  >
                    <strong className="text-sm font-semibold text-gray-900 dark:text-gray-50">
                      {kind.label}
                    </strong>
                    <span className="text-xs text-gray-500 dark:text-gray-400">{kind.use}</span>
                  </button>
                ))}
              </div>
            </Card>
          )}

          {activeTab && (
            <DashboardGridComponent
              projectId={projectId}
              panels={activeTab.panels}
              timeRange={timeRange}
              isEditing={isEditing}
              refreshToken={refreshToken}
              filters={filters}
              variables={selected.variables}
              variableValues={variableValues}
              onLayoutChange={(panels) => persistTabPanels(selected, activeTab.id, panels)}
              onEditPanel={(panel) => setEditingPanel(panel)}
              onDeletePanel={handleDeletePanel}
            />
          )}
        </>
      )}

      {showVariableEditor && selected && (
        <VariableEditorModalComponent
          variables={selected.variables}
          onSave={handleSaveVariables}
          onCancel={() => setShowVariableEditor(false)}
        />
      )}

      {editingPanel && (
        <PanelEditModalComponent
          projectId={projectId}
          panel={editingPanel === 'new' ? null : editingPanel}
          initialType={newPanelType}
          onSave={handleSavePanel}
          onCancel={() => setEditingPanel(null)}
        />
      )}

      {wafTemplate && (
        <AwsWafPresetModalComponent
          projectId={projectId}
          onCreate={(choice) => handleCreateWafDashboard(wafTemplate, choice)}
          onCancel={() => setWafTemplate(null)}
        />
      )}

      {showImportModal && (
        <ImportDashboardModalComponent
          projectId={projectId}
          onImported={handleImported}
          onCancel={() => setShowImportModal(false)}
        />
      )}

      {showFolderManager && (
        <FolderManagerModalComponent
          projectId={projectId}
          folders={folders}
          onChange={loadFolders}
          onCancel={() => setShowFolderManager(false)}
        />
      )}

      {showJsonModal && selected && (
        <Modal
          title={`${selected.title} - JSON`}
          open
          onCancel={() => setShowJsonModal(false)}
          footer={
            <>
              <Button
                onClick={() => {
                  navigator.clipboard
                    .writeText(dashboardExportJSON(selected))
                    .then(() => message.success('Copied to clipboard'))
                    .catch(() => message.error("Couldn't copy: select the JSON and copy it"));
                }}
              >
                Copy
              </Button>
              <Button
                type="primary"
                icon={<ExportOutlined />}
                onClick={() => handleExport(selected)}
              >
                Download
              </Button>
            </>
          }
          width={720}
        >
          <p className="mt-0 text-sm text-gray-600 dark:text-gray-300">
            What Export writes. Import it in any project with Source set to Obzly dashboard JSON.
          </p>
          <pre className="max-h-[60vh] overflow-auto rounded bg-gray-50 p-3 text-xs dark:bg-gray-900">
            {dashboardExportJSON(selected)}
          </pre>
        </Modal>
      )}
    </div>
  );
};
