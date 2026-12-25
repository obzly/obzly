import { DownloadOutlined, LoadingOutlined, ReloadOutlined } from '@ant-design/icons';
import { Alert, App, Button, Drawer, Dropdown, Segmented, Select, Spin, Tooltip } from 'antd';
import { type JSX, useCallback, useEffect, useState } from 'react';

import { IS_CONTROL_PLANE } from '../../../constants';
import {
  type RumApp,
  type RumAppsResponse,
  type RumFilter,
  type RumQuery,
  type RumRange,
  rumApi,
} from '../../../entity/rum';
import { getHttpStatus } from '../../../shared/api/apiHelper';
import { downloadText, toCSV, useConfirmLeave, useVisibleInterval } from '../../../shared/lib';
import { useSite } from '../../../shared/site';
import { PageHeader, PillTabs } from '../../../shared/ui/v2';
import { csvName, errorsCsv, pagesCsv } from '../lib/csv';
import { shorten } from '../lib/format';
import { RANGES, isLongRange } from '../lib/ranges';
import {
  SECTION_TABS,
  type SectionKey,
  initialRange,
  initialSection,
  rememberApp,
  rememberRange,
  rememberSection,
  rememberedApp,
} from '../lib/remembered';
import { snippetTarget } from '../lib/snippet';
import { isLimitReached } from '../lib/status';
import { ErrorDetail } from './ErrorDetail';
import { ErrorsSection } from './ErrorsSection';
import { FilterPicker } from './FilterPicker';
import { Onboarding, WaitingForData } from './Onboarding';
import { OverviewSection } from './OverviewSection';
import { PageDetail } from './PageDetail';
import { PagesSection } from './PagesSection';
import { SessionDetail } from './SessionDetail';
import { SessionsSection } from './SessionsSection';
import { WebAppsSection } from './WebAppsSection';
import type { OpenTrace } from './parts';
import type { Detail, SectionProps } from './section';

// "Last event" and today's counts move while someone checks their setup.
const APPS_REFRESH_MS = 30_000;

const DRAWER_WIDTH: Record<Detail['kind'], number> = { page: 1100, error: 760, session: 700 };

const drawerTitle = (detail: Detail): string => {
  if (detail.kind === 'page') return detail.page;
  return detail.kind === 'error' ? 'Error' : `Session ${detail.id.slice(0, 6)}`;
};

interface Props {
  projectId: string;
  contentHeight: number;
  onOpenTrace: OpenTrace;
  /** Opens the Sites list (Obzly admins only; absent for everyone else). */
  onManageSites?: () => void;
  /** This deployment's own host name for visitors' data, if it has one. */
  rumHost?: string;
  /** From a link: the section and web app to open. */
  initialView?: { section?: string; appId?: string };
}

export const RumComponent = ({
  projectId,
  contentHeight,
  onOpenTrace,
  onManageSites,
  rumHost,
  initialView,
}: Props): JSX.Element => {
  const { message } = App.useApp();
  const { selectedSite } = useSite();
  const confirmLeave = useConfirmLeave();

  const [section, setSection] = useState<SectionKey>(() => initialSection(initialView?.section));
  const [data, setData] = useState<RumAppsResponse | null>(null);
  const [loadError, setLoadError] = useState<{ status?: number; message: string } | null>(null);
  const [appId, setAppId] = useState(initialView?.appId ?? rememberedApp(projectId));
  const [isAdding, setIsAdding] = useState(false);
  const [range, setRange] = useState<RumRange>(initialRange);
  const [filter, setFilter] = useState<RumFilter | undefined>(undefined);
  const [refreshToken, setRefreshToken] = useState(0);
  // Details opened from details (error, session, error …); the last one shows.
  const [details, setDetails] = useState<Detail[]>([]);

  const loadApps = useCallback(
    async (isCancelled: () => boolean = () => false, quiet = false) => {
      try {
        const response = await rumApi.apps(projectId);
        if (isCancelled()) return;
        setData({ ...response, apps: response.apps ?? [] });
        setLoadError(null);
      } catch (e) {
        if (isCancelled() || quiet) return;
        setLoadError({ status: getHttpStatus(e), message: (e as Error).message });
      }
    },
    [projectId],
  );

  useEffect(() => {
    let cancelled = false;
    void loadApps(() => cancelled);
    return () => {
      cancelled = true;
    };
  }, [loadApps]);

  const app = data?.apps.find((item) => item.id === appId) ?? data?.apps[0];
  useVisibleInterval(
    () => void loadApps(undefined, true),
    APPS_REFRESH_MS,
    !!data && (section === 'web-apps' || !app?.lastEventAt),
  );

  const changeSection = (next: SectionKey) => {
    setSection(next);
    setIsAdding(false);
    rememberSection(next);
  };

  const changeRange = (next: RumRange) => {
    setRange(next);
    rememberRange(next);
  };

  const changeApp = (id: string) => {
    if (id === app?.id) {
      setIsAdding(false);
      return;
    }
    setAppId(id);
    setIsAdding(false);
    // Another app has other pages and releases.
    setFilter(undefined);
    rememberApp(projectId, id);
  };

  const addApp = () => {
    changeSection('web-apps');
    setIsAdding(true);
  };

  const handleSaved = (saved: RumApp) => {
    setData((current) => {
      if (!current) return current;
      const known = current.apps.some((item) => item.id === saved.id);
      return {
        ...current,
        apps: known
          ? current.apps.map((item) => (item.id === saved.id ? { ...item, ...saved } : item))
          : [...current.apps, saved],
      };
    });
    changeApp(saved.id);
    void loadApps(undefined, true);
  };

  const handleDeleted = () => {
    setData((current) =>
      current ? { ...current, apps: current.apps.filter((item) => item.id !== app?.id) } : current,
    );
    setAppId(undefined);
    setFilter(undefined);
    void loadApps(undefined, true);
  };

  const refresh = () => {
    setRefreshToken((token) => token + 1);
    void loadApps(undefined, !!data);
  };

  const exportCsv = async (kind: 'pages' | 'errors', query: RumQuery, name: string) => {
    try {
      const rows =
        kind === 'pages'
          ? pagesCsv(await rumApi.pages(projectId, query))
          : errorsCsv(await rumApi.errors(projectId, query));
      if (!rows) {
        message.info('Nothing to export: filters need a range up to 24 hours');
        return;
      }
      downloadText(csvName(kind, name, range), toCSV(rows), 'text/csv');
    } catch (e) {
      message.error((e as Error).message);
    }
  };

  const target = snippetTarget(selectedSite?.id, rumHost);
  const isRelayOff = IS_CONTROL_PLANE && !!selectedSite && !selectedSite.rumRelay;
  const detail = details[details.length - 1];

  const renderBody = () => {
    if (!data) {
      if (!loadError) {
        return (
          <div className="flex justify-center p-12" role="status" aria-label="Loading">
            <Spin indicator={<LoadingOutlined spin />} />
          </div>
        );
      }
      if (loadError.status === 404) {
        return (
          <Alert
            type="warning"
            showIcon
            title="This Site needs Obzly v1.3.7"
            description="It runs an older version without real user monitoring. Upgrade the Site, then open this page again."
          />
        );
      }
      return (
        <Alert
          type="error"
          showIcon
          title="Couldn't load the web apps"
          description={loadError.message}
          action={
            <Button size="small" onClick={refresh}>
              Try again
            </Button>
          }
        />
      );
    }

    if (section === 'web-apps') {
      return (
        <WebAppsSection
          projectId={projectId}
          data={data}
          selected={app}
          isAdding={isAdding}
          target={target}
          onSelect={(id) => {
            if (isAdding || id !== app?.id) confirmLeave(() => changeApp(id));
          }}
          onAdding={(adding) => confirmLeave(() => setIsAdding(adding))}
          onSaved={handleSaved}
          onDeleted={handleDeleted}
        />
      );
    }
    if (!app) return <Onboarding canManage={data.canManage} onAdd={addApp} />;

    const query: RumQuery = { app: app.id, range, filter };
    const shared: SectionProps = {
      projectId,
      app,
      query,
      refreshToken,
      onRefresh: refresh,
      onFilter: setFilter,
      onOpen: (next) => setDetails((current) => [...current, next]),
      onOpenTrace,
    };

    return (
      <>
        <div className="flex flex-wrap items-center gap-2.5">
          <Select
            aria-label="Web app"
            className="min-w-[160px]"
            popupMatchSelectWidth={false}
            value={app.id}
            onChange={changeApp}
            options={data.apps.map((item) => ({ value: item.id, label: item.name }))}
          />
          <FilterPicker projectId={projectId} query={query} onChange={setFilter} />
          <span className="min-w-[200px] flex-1 text-xs text-gray-500 dark:text-gray-400">
            Numbers come from visitors&apos; browsers and can&apos;t be verified.
          </span>
          <Segmented
            aria-label="Time range"
            value={range}
            onChange={changeRange}
            options={RANGES.map(({ value, label }) => ({ value, label }))}
          />
          <Tooltip title="Refresh">
            <Button icon={<ReloadOutlined />} aria-label="Refresh" onClick={refresh} />
          </Tooltip>
          <Dropdown
            trigger={['click']}
            menu={{
              items: [
                { key: 'pages', label: 'Pages (CSV)' },
                { key: 'errors', label: 'Errors (CSV)' },
              ],
              onClick: ({ key }) => void exportCsv(key as 'pages' | 'errors', query, app.name),
            }}
          >
            <Button icon={<DownloadOutlined />}>Export</Button>
          </Dropdown>
        </div>

        {!app.enabled && (
          <Alert
            type="info"
            showIcon
            title={`"${app.name}" is turned off, so nothing new is collected.`}
          />
        )}
        {isLimitReached(app) && (
          <Alert
            type="warning"
            showIcon
            title="Today's daily limit is reached. Collection starts again at 00:00 UTC."
          />
        )}
        {filter && isLongRange(range) && (
          <Alert
            type="info"
            showIcon
            title="Filters need a range up to 24 hours, so some numbers are missing here."
            action={
              <Button size="small" onClick={() => changeRange('24h')}>
                Show 24 hours
              </Button>
            }
          />
        )}

        {/* Keyed by app so one app's numbers never show under another's name. */}
        {section === 'overview' && (
          <OverviewSection
            key={app.id}
            {...shared}
            onShowPages={() => changeSection('pages')}
            onShowErrors={() => changeSection('errors')}
            waiting={<WaitingForData app={app} target={target} />}
          />
        )}
        {section === 'pages' && <PagesSection key={app.id} {...shared} />}
        {section === 'errors' && <ErrorsSection key={app.id} {...shared} />}
        {section === 'sessions' && <SessionsSection key={app.id} {...shared} />}

        <Drawer
          open={!!detail}
          onClose={() => setDetails([])}
          size={detail ? Math.min(DRAWER_WIDTH[detail.kind], window.innerWidth * 0.94) : undefined}
          destroyOnHidden
          title={
            detail && (
              <bdi className="[overflow-wrap:anywhere]" title={drawerTitle(detail)}>
                {shorten(drawerTitle(detail), 200)}
              </bdi>
            )
          }
          extra={
            details.length > 1 && (
              <Button size="small" onClick={() => setDetails((current) => current.slice(0, -1))}>
                Back
              </Button>
            )
          }
        >
          {detail?.kind === 'page' && (
            <PageDetail key={detail.page} {...shared} page={detail.page} />
          )}
          {detail?.kind === 'error' && (
            <ErrorDetail key={detail.group} {...shared} group={detail.group} />
          )}
          {detail?.kind === 'session' && (
            <SessionDetail key={detail.id} {...shared} sessionId={detail.id} />
          )}
        </Drawer>
      </>
    );
  };

  return (
    <div className="flex min-w-0 grow">
      <div className="w-full overflow-y-auto" style={{ height: contentHeight }}>
        <div className="flex max-w-[1400px] flex-col gap-5 px-1 pt-2 pb-8">
          <PageHeader
            title="Real user monitoring"
            subtitle="How your pages load and behave in visitors' own browsers"
            actions={
              <PillTabs
                items={SECTION_TABS}
                active={section}
                onChange={(next) => {
                  if (isAdding || next !== section) confirmLeave(() => changeSection(next));
                }}
                label="Real user monitoring views"
              />
            }
          />
          {isRelayOff && data && (
            <Alert
              type="warning"
              showIcon
              title="Visitor data is turned off for this Site"
              description={
                onManageSites
                  ? 'Visitors send to the control plane, which passes the data on. Turn on "Visitor data (RUM)" for this Site under Sites (only the root admin can).'
                  : 'Visitors send to the control plane, which passes the data on. An Obzly admin must turn on "Visitor data (RUM)" for this Site first.'
              }
              action={
                onManageSites && (
                  <Button size="small" onClick={onManageSites}>
                    Open Sites
                  </Button>
                )
              }
            />
          )}
          {renderBody()}
        </div>
      </div>
    </div>
  );
};
