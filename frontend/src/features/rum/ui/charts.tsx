import type { EChartsOption } from 'echarts';
import { type JSX, useCallback } from 'react';

import type { RumOverview } from '../../../entity/rum';
import { WEB_VITALS } from '../../../shared/lib/webVitals';
import { type ChartColors, EChart, baseOption, timeAxis, valueAxis } from '../../synthetics';
import { formatMs, formatNumber } from '../lib/format';
import { type Point, lonePoints } from '../lib/lonePoints';

type ChartData = Pick<RumOverview, 'from' | 'to' | 'series'>;

const HEIGHT = 220;

const seconds = (ms: number): string => `${ms / 1000} s`;

/** LCP per bucket; a bucket nobody reported in is a gap, not 0. */
export const LcpChart = ({ data }: { data: ChartData }): JSX.Element => {
  const option = useCallback(
    (colors: ChartColors): EChartsOption => {
      const points = data.series.map((point): Point => [Date.parse(point.time), point.lcp]);
      return {
        ...baseOption(colors),
        legend: { show: false },
        xAxis: timeAxis(colors, Date.parse(data.from), Date.parse(data.to)),
        yAxis: {
          ...valueAxis(colors, seconds),
          // Room for the limit line even when every bucket is well below it.
          max: ({ max }: { max: number }) =>
            Math.ceil(Math.max(max, WEB_VITALS.lcp.good * 1.2) / 1000) * 1000,
        },
        series: [
          {
            type: 'line',
            name: 'LCP',
            data: points,
            connectNulls: false,
            showSymbol: false,
            lineStyle: { width: 2 },
            color: colors.accent,
            tooltip: {
              valueFormatter: (value) => (typeof value === 'number' ? formatMs(value) : 'No data'),
            },
            markLine: {
              silent: true,
              symbol: 'none',
              lineStyle: { color: colors.status.warn, type: 'dashed' },
              label: {
                formatter: 'good up to 2.5 s',
                position: 'insideEndTop',
                color: colors.muted,
                fontSize: 11,
              },
              data: [{ yAxis: WEB_VITALS.lcp.good }],
            },
          },
          {
            // Dots only. A line, because the app's ECharts build has no scatter type.
            type: 'line',
            data: lonePoints(points),
            lineStyle: { opacity: 0 },
            showSymbol: true,
            showAllSymbol: true,
            symbol: 'circle',
            symbolSize: 7,
            silent: true,
            color: colors.accent,
            // The line's tooltip has the value already.
            tooltip: { show: false },
          },
        ],
      };
    },
    [data],
  );
  return (
    <div role="img" aria-label="LCP at the 75th percentile over time">
      <EChart option={option} height={HEIGHT} />
    </div>
  );
};

export const ViewsChart = ({ data }: { data: ChartData }): JSX.Element => {
  const option = useCallback(
    (colors: ChartColors): EChartsOption => ({
      ...baseOption(colors),
      legend: { show: false },
      xAxis: timeAxis(colors, Date.parse(data.from), Date.parse(data.to)),
      yAxis: { ...valueAxis(colors, formatNumber), minInterval: 1 },
      series: [
        {
          type: 'bar',
          name: 'Page views',
          data: data.series.map((point) => [Date.parse(point.time), point.views]),
          color: colors.status.info,
          itemStyle: { borderRadius: [3, 3, 0, 0] },
          barMaxWidth: 28,
          tooltip: { valueFormatter: (value) => formatNumber(Number(value)) },
        },
      ],
    }),
    [data],
  );
  return (
    <div role="img" aria-label="Page views over time">
      <EChart option={option} height={HEIGHT} />
    </div>
  );
};
