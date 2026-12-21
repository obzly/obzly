import { renderToString } from 'react-dom/server';
import { describe, expect, it } from 'vitest';

import { visibleText } from '../lib/testing/visibleText';
import { LogMessageComponent } from './LogMessageComponent';

describe('LogMessageComponent', () => {
  it('shows a JSON message indented, with Copy raw', () => {
    const html = renderToString(<LogMessageComponent message='{"level":"warn","user":{"id":7}}' />);

    expect(visibleText(html)).toContain('{\n  "level": "warn",\n  "user": {\n    "id": 7\n  }\n}');
    expect(html).toContain('data-testid="log-message-json"');
    expect(visibleText(html)).toContain('Copy raw');
  });

  it('shows any other message as stored, without Copy raw', () => {
    const message = 'GET /api/v1/orders {"partial": took 12ms';
    const html = renderToString(<LogMessageComponent message={message} />);

    expect(visibleText(html)).toContain(message);
    expect(html).not.toContain('log-message-json');
    expect(visibleText(html)).not.toContain('Copy raw');
  });
});
