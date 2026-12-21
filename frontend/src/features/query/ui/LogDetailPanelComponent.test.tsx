import { renderToString } from 'react-dom/server';
import { describe, expect, it } from 'vitest';

import type { LogItem } from '../../../entity/query';
import { LogLevel } from '../../../entity/query/model/LogLevel';
import { visibleText } from '../../../shared/lib/testing/visibleText';
import { LogDetailPanelComponent } from './LogDetailPanelComponent';

const log = (message: string): LogItem => ({
  id: 'l1',
  projectId: 'p1',
  timestamp: '2026-12-21T10:00:00.000Z',
  createdAt: '2026-12-21T10:00:00.000Z',
  level: LogLevel.INFO,
  message,
  clientIp: '',
  fields: { service_name: 'checkout' },
});

const render = (message: string, variant: 'side' | 'inline', viewMode: 'json' | 'table') =>
  visibleText(
    renderToString(
      <LogDetailPanelComponent
        log={log(message)}
        variant={variant}
        viewMode={viewMode}
        onViewModeChange={() => {}}
        onClose={() => {}}
      />,
    ),
  );

const compact = '{"msg":"payment failed","order":{"id":4417}}';
const indented = '{\n  "msg": "payment failed",\n  "order": {\n    "id": 4417\n  }\n}';

describe('LogDetailPanelComponent', () => {
  it('shows a JSON message stored on one line indented, in the panel and its table', () => {
    expect(render(compact, 'side', 'json')).toContain(indented);
    expect(render(compact, 'side', 'table')).toContain(indented);
    expect(render(compact, 'inline', 'table')).toContain(indented);
  });

  it('adds the indented message above the record JSON in a row', () => {
    expect(render(compact, 'inline', 'json')).toContain(indented);
  });

  it('leaves a plain message as stored', () => {
    const html = render('payment failed for order 4417', 'inline', 'json');

    expect(html).toContain('payment failed for order 4417');
    expect(html).not.toContain('Copy raw');
  });
});
