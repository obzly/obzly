import { DeleteOutlined, EditOutlined, HolderOutlined } from '@ant-design/icons';
import { Button, Popconfirm } from 'antd';
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
// The /legacy entry keeps react-grid-layout v1's runtime API; only the types
// changed (`Layout` is now the array, `LayoutItem` one item).
import RGL, { type Layout, WidthProvider } from 'react-grid-layout/legacy';

import 'react-grid-layout/css/styles.css';
import 'react-resizable/css/styles.css';

import type { Panel, Variable } from '../../../entity/dashboards';
import type { TimeRange } from '../../query';
import { type DashboardFilters, applyFiltersToPanel } from '../lib/dashboardFilters';
import { applyVariablesToPanel } from '../lib/dashboardVariables';
import { describePanel } from '../lib/panelDescription';
import { type PanelQueue, createPanelQueue } from '../lib/panelQueue';
import { PanelChartComponent } from './PanelChartComponent';

const GridLayout = WidthProvider(RGL);

const GRID_COLUMNS = 12;
const ROW_HEIGHT_PX = 28;
const GRID_GAP_PX = 16;

// Panels this close below the fold count as on screen, so they're ready when scrolled to.
const VISIBLE_MARGIN_PX = 200;

/** Whether the element is on screen, read when asked (the panel queue asks as slots free up). */
const useIsVisible = (ref: React.RefObject<HTMLElement | null>): (() => boolean) => {
  const visible = useRef<boolean | undefined>(undefined);

  useEffect(() => {
    const element = ref.current;
    if (!element || typeof IntersectionObserver === 'undefined') return;
    const observer = new IntersectionObserver(
      (entries) => {
        for (const entry of entries) visible.current = entry.isIntersecting;
      },
      { rootMargin: `${VISIBLE_MARGIN_PX}px 0px` },
    );
    observer.observe(element);
    return () => observer.disconnect();
  }, [ref]);

  // Before the observer's first report (panels query as they mount), measure.
  return useCallback(() => {
    if (visible.current !== undefined) return visible.current;
    const rect = ref.current?.getBoundingClientRect();
    if (!rect) return false;
    return rect.bottom > -VISIBLE_MARGIN_PX && rect.top < window.innerHeight + VISIBLE_MARGIN_PX;
  }, [ref]);
};

// Memoized so the filtered panel keeps its identity across grid re-renders;
// otherwise every drag or state change refetched every panel.
const DashboardPanelChart = ({
  projectId,
  panel,
  filters,
  variables,
  variableValues,
  timeRange,
  refreshToken,
  queue,
}: {
  projectId: string;
  panel: Panel;
  filters?: DashboardFilters;
  variables?: Variable[];
  variableValues?: Record<string, string>;
  timeRange: TimeRange;
  refreshToken?: number;
  queue: PanelQueue;
}): React.JSX.Element => {
  const ref = useRef<HTMLDivElement>(null);
  const isVisible = useIsVisible(ref);
  const derivedPanel = useMemo(
    () =>
      applyFiltersToPanel(
        variableValues ? applyVariablesToPanel(panel, variableValues, variables) : panel,
        filters ?? {},
      ),
    [panel, filters, variables, variableValues],
  );

  return (
    <div ref={ref} className="min-h-0 flex-1 px-3 pb-3">
      <PanelChartComponent
        projectId={projectId}
        panel={derivedPanel}
        timeRange={timeRange}
        refreshToken={refreshToken}
        queue={queue}
        isVisible={isVisible}
      />
    </div>
  );
};

interface Props {
  projectId: string;
  panels: Panel[];
  timeRange: TimeRange;
  isEditing: boolean;
  refreshToken?: number;
  filters?: DashboardFilters;
  variables?: Variable[];
  variableValues?: Record<string, string>;
  onLayoutChange?: (panels: Panel[]) => void;
  onEditPanel?: (panel: Panel) => void;
  onDeletePanel?: (panelId: string) => void;
}

export const DashboardGridComponent = ({
  projectId,
  panels,
  timeRange,
  isEditing,
  refreshToken,
  filters,
  variables,
  variableValues,
  onLayoutChange,
  onEditPanel,
  onDeletePanel,
}: Props): React.JSX.Element => {
  // One per dashboard view: its panels take turns querying the Site.
  const [queue] = useState(createPanelQueue);
  const layout: Layout = panels.map((panel) => ({
    i: panel.id,
    x: panel.gridPos.x,
    y: panel.gridPos.y,
    w: panel.gridPos.w,
    h: panel.gridPos.h,
    minW: 2,
    minH: 3,
  }));

  const handleLayoutChange = (newLayout: Layout) => {
    if (!isEditing || !onLayoutChange) return;

    const updated = panels.map((panel) => {
      const item = newLayout.find((l) => l.i === panel.id);
      if (!item) return panel;
      return { ...panel, gridPos: { x: item.x, y: item.y, w: item.w, h: item.h } };
    });
    onLayoutChange(updated);
  };

  if (panels.length === 0) {
    return (
      <div className="flex h-64 items-center justify-center rounded-2xl border border-dashed border-gray-300 text-sm text-gray-500 dark:border-gray-600 dark:text-gray-400">
        No panels yet - add one to get started
      </div>
    );
  }

  return (
    <GridLayout
      layout={layout}
      cols={GRID_COLUMNS}
      rowHeight={ROW_HEIGHT_PX}
      margin={[GRID_GAP_PX, GRID_GAP_PX]}
      containerPadding={[0, 0]}
      isDraggable={isEditing}
      isResizable={isEditing}
      onLayoutChange={handleLayoutChange}
      draggableHandle=".panel-drag-handle"
      compactType="vertical"
    >
      {panels.map((panel) => (
        <section
          key={panel.id}
          aria-label={panel.title || 'Untitled panel'}
          className={`flex flex-col overflow-hidden rounded-2xl border bg-white dark:bg-gray-800 ${
            isEditing
              ? 'border-accent-500/40 dark:border-accent-400/30'
              : 'border-gray-200 dark:border-gray-700'
          }`}
        >
          <div className="flex shrink-0 items-start justify-between gap-2 px-4 pt-3 pb-1">
            <div className="flex min-w-0 items-start gap-1.5">
              {isEditing && (
                <HolderOutlined
                  title="Drag to move; drag the corner to resize"
                  className="panel-drag-handle mt-0.5 cursor-move text-gray-400 dark:text-gray-400"
                />
              )}
              <div className="min-w-0">
                <h3 className="m-0 truncate text-[15px] font-semibold text-gray-900 dark:text-gray-50">
                  {panel.title || 'Untitled panel'}
                </h3>
                <p className="m-0 truncate text-xs text-gray-500 dark:text-gray-400">
                  {describePanel(panel)}
                </p>
              </div>
            </div>

            {isEditing && (
              <div className="flex flex-shrink-0 gap-1">
                <Button
                  size="small"
                  type="text"
                  icon={<EditOutlined />}
                  aria-label="Edit panel"
                  title="Edit panel"
                  onClick={() => onEditPanel?.(panel)}
                />
                <Popconfirm title="Delete this panel?" onConfirm={() => onDeletePanel?.(panel.id)}>
                  <Button
                    size="small"
                    type="text"
                    danger
                    icon={<DeleteOutlined />}
                    aria-label="Delete panel"
                    title="Delete panel"
                  />
                </Popconfirm>
              </div>
            )}
          </div>

          <DashboardPanelChart
            projectId={projectId}
            panel={panel}
            filters={filters}
            variables={variables}
            variableValues={variableValues}
            timeRange={timeRange}
            refreshToken={refreshToken}
            queue={queue}
          />
        </section>
      ))}
    </GridLayout>
  );
};
