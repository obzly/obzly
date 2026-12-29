import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';

import { SqlErrorComponent } from './SqlErrorComponent';

describe('SqlErrorComponent', () => {
  it('keeps the lines and spaces of the statement excerpt', () => {
    const html = renderToStaticMarkup(
      <SqlErrorComponent
        message={'invalid query: Parser Error: syntax error\n\nLINE 1: SELEC 1\n        ^'}
      />,
    );

    expect(html).toMatch(/Parser Error: syntax error<pre[^>]*>LINE 1: SELEC 1\n {8}\^<\/pre>/);
  });

  it('shows any other error as it is', () => {
    expect(renderToStaticMarkup(<SqlErrorComponent message="Site is down" />)).toBe('Site is down');
  });
});
