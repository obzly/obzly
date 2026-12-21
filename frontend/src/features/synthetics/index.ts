// Tab pages are not exported here: they load on demand (widgets/main/ui/tabPages.ts),
// and re-exporting one would pull it into every chunk that imports this file.
// Shared with the Infrastructure tab.
export { EChart, type ChartColors } from './ui/EChart';
export { IconAction, Panel } from './ui/parts';
export { baseOption, timeAxis, valueAxis } from './lib/chartOptions';
