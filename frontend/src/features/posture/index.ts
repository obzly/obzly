// Tab pages are not exported here: they load on demand (widgets/main/ui/tabPages.ts),
// and re-exporting one would pull it into every chunk that imports this file.
export type { PostureView } from './ui/PostureComponent';
export { ResourcePosturePanel } from './ui/ResourcePosturePanel';
