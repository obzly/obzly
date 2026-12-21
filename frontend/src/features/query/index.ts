// Tab pages are not exported here: they load on demand (widgets/main/ui/tabPages.ts),
// and re-exporting one would pull it into every chunk that imports this file.
export { QueryBuilderComponent } from './ui/QueryBuilderComponent';
export type { TimeRange } from './ui/TimeRangePickerComponent';
export { TimeRangePickerComponent } from './ui/TimeRangePickerComponent';
