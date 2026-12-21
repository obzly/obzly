// Self-hosted: no request to a font CDN, so air-gapped installs and the CSP stay first-party.
import '@fontsource-variable/jost';
import dayjs from 'dayjs';
import relativeTime from 'dayjs/plugin/relativeTime';
import timezone from 'dayjs/plugin/timezone';
import utc from 'dayjs/plugin/utc';
import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';

import './index.css';
import '@fontsource-variable/jost/wght-italic.css';

import App from './App.tsx';
import { migrateStoredQueryNames } from './features/query/lib/nameMigration';
import { installChunkReloadHandler } from './shared/lib/lazyWithReload';

dayjs.extend(utc);
dayjs.extend(timezone);
dayjs.extend(relativeTime);

migrateStoredQueryNames();
installChunkReloadHandler();

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
