// Tab pages are not exported here: they load on demand (widgets/main/ui/tabPages.ts),
// and re-exporting one would pull it into every chunk that imports this file.
// Reused by the log search page's volume histogram.
export { PanelChartComponent } from './ui/PanelChartComponent';
export { default as echarts } from './ui/echartsSetup';
export { computeAutoBucketMs } from './ui/bucketInterval';
