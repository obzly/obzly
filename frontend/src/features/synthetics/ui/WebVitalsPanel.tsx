import { LoadingOutlined } from '@ant-design/icons';
import { Spin } from 'antd';
import type { EChartsOption } from 'echarts';
import { useCallback, useEffect, useRef, useState } from 'react';

import { type CheckView, type PromQLSeries, syntheticsApi } from '../../../entity/synthetics';
import { type VitalKey, formatVital } from '../lib/browser';
import { baseOption, timeAxis, valueAxis } from '../lib/chartOptions';
import { formatMs } from '../lib/format';
import { maxBy, mean, mergedQuantile, quantileResolution, selector } from '../lib/queries';
import { rangeCache } from '../lib/rangeCache';
import { RANGE_SECONDS, type RangeKey } from '../lib/useMonitorData';
import { VitalTiles } from './BrowserRunDetail';
import { type ChartColors, EChart } from './EChart';
import { Panel } from './parts';

interface Props {
  check: CheckView;
  range: RangeKey;
  /** A location to narrow to; undefined for all. */
  location?: string;
  /** The page's refresh tick. */
  refresh?: number;
}

/** p75 over the range per location, so a location filter needs no new query. */
interface VitalTotals {
  times: PromQLSeries[];
  cls: PromQLSeries[];
}

interface VitalData {
  totals: VitalTotals;
  times: PromQLSeries[];
  cls: PromQLSeries[];
  from: number;
  to: number;
}

const TIMES: { key: VitalKey; label: string }[] = [
  { key: 'lcp', label: 'LCP' },
  { key: 'fcp', label: 'FCP' },
  { key: 'ttfb', label: 'TTFB' },
];
const vitalTotals = rangeCache<VitalTotals>();

/** A browser monitor's Web Vitals: p75 over the range, and each over time. */
export const WebVitalsPanel = ({ check, range, location, refresh = 0 }: Props) => {
  const [data, setData] = useState<VitalData>();
  const [error, setError] = useState<string>();
  const shownRange = useRef<RangeKey>(undefined);

  useEffect(() => {
    const controller = new AbortController();
    const { siteId, projectId } = check.destination;
    const to = Date.now();
    const seconds = RANGE_SECONDS[range];
    const from = to - seconds * 1000;
    const bucket = Math.max(60, Math.round(seconds / 120));
    const resolution = quantileResolution(check.intervalSeconds);
    const only = `check_id="${check.id}"`;
    const times = selector('synthetics_web_vital_seconds', only);
    const cls = selector('synthetics_web_vital_cls', only);
    const instant = (query: string) =>
      syntheticsApi.promql(siteId, projectId, { query, instant: true }, controller.signal);
    const ranged = (query: string) =>
      syntheticsApi.promql(
        siteId,
        projectId,
        {
          query,
          start: new Date(from).toISOString(),
          end: new Date(to).toISOString(),
          stepSeconds: bucket,
        },
        controller.signal,
      );
    if (shownRange.current !== range) {
      shownRange.current = range;
      setData(undefined);
      setError(undefined);
    }
    Promise.all([
      vitalTotals.load(`${check.id}|${check.version}|${siteId}/${projectId}|${range}`, async () => {
        const [timesP75, clsP75] = await Promise.all([
          instant(mergedQuantile(0.75, 'vital, location', times, seconds, resolution)),
          instant(mergedQuantile(0.75, 'location', cls, seconds, resolution)),
        ]);
        return { times: timesP75.series, cls: clsP75.series };
      }),
      ranged(mean('vital, location', times, bucket)),
      ranged(mean('location', cls, bucket)),
    ])
      .then(([totals, timeSeries, clsSeries]) => {
        setData({ totals, times: timeSeries.series, cls: clsSeries.series, from, to });
        setError(undefined);
      })
      .catch((reason: Error) => {
        if (!controller.signal.aborted) setError(reason.message);
      });
    return () => controller.abort();
  }, [check, range, refresh]);

  const here = (series: PromQLSeries[]) =>
    location ? series.filter((item) => item.labels.location === location) : series;

  // The slowest location stands for all of them, as for the percentiles above.
  const p75 = (key: VitalKey): number | undefined => {
    const series =
      key === 'cls'
        ? here(data?.totals.cls ?? [])
        : here(data?.totals.times ?? []).filter((item) => item.labels.vital === key);
    const values = series.flatMap((item) => item.points.map((point) => point.value));
    if (!values.length) return undefined;
    return Math.max(...values) * (key === 'cls' ? 1 : 1000);
  };

  const timesChart = useCallback(
    (colors: ChartColors): EChartsOption => {
      const series = maxBy(here(data?.times ?? []), ['vital']);
      return {
        ...baseOption(colors),
        tooltip: {
          ...baseOption(colors).tooltip,
          valueFormatter: (value) => (value == null ? 'no data' : formatMs(Number(value))),
        },
        xAxis: timeAxis(colors, data?.from ?? 0, data?.to ?? 0),
        yAxis: valueAxis(colors, (value) => formatMs(value)),
        series: TIMES.map((vital, index) => ({
          name: vital.label,
          type: 'line',
          showSymbol: false,
          lineStyle: { width: 1.6 },
          itemStyle: { color: colors.series[index % colors.series.length] },
          data: (series.find((item) => item.labels.vital === vital.key)?.points ?? []).map(
            (point) => [Date.parse(point.timestamp), Math.round(point.value * 1000)],
          ),
        })),
      };
    },
    [data, location],
  );
  const clsChart = useCallback(
    (colors: ChartColors): EChartsOption => ({
      ...baseOption(colors),
      legend: { show: false },
      tooltip: {
        ...baseOption(colors).tooltip,
        valueFormatter: (value) => (value == null ? 'no data' : formatVital('cls', Number(value))),
      },
      xAxis: timeAxis(colors, data?.from ?? 0, data?.to ?? 0),
      yAxis: valueAxis(colors),
      series: maxBy(here(data?.cls ?? []), []).map((item) => ({
        name: 'CLS',
        type: 'line',
        showSymbol: false,
        lineStyle: { width: 1.6 },
        itemStyle: { color: colors.series[3 % colors.series.length] },
        data: item.points.map((point) => [Date.parse(point.timestamp), point.value]),
      })),
    }),
    [data, location],
  );

  return (
    <Panel
      title="Web Vitals"
      subtitle={`p75 over the range${location ? '' : ', the slowest location'}; failed runs aren't counted`}
    >
      {error ? (
        <span className="text-sm text-red-600 dark:text-red-400">{error}</span>
      ) : !data ? (
        <div className="flex justify-center py-8">
          <Spin indicator={<LoadingOutlined spin />} />
        </div>
      ) : (
        <div className="flex flex-col gap-4">
          <VitalTiles
            values={{ lcp: p75('lcp'), fcp: p75('fcp'), ttfb: p75('ttfb'), cls: p75('cls') }}
          />
          <div className="grid gap-4 lg:grid-cols-3">
            <div className="lg:col-span-2">
              <div className="mb-1 text-xs text-gray-500 dark:text-gray-400">
                Paint and server times, average per bucket
              </div>
              <EChart option={timesChart} height={220} />
            </div>
            <div>
              <div className="mb-1 text-xs text-gray-500 dark:text-gray-400">
                Layout shift (CLS), average per bucket
              </div>
              <EChart option={clsChart} height={220} />
            </div>
          </div>
        </div>
      )}
    </Panel>
  );
};
