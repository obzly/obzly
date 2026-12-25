import { describe, expect, it } from 'vitest';

import { readSettings } from './settings';

const SCRIPT = 'https://rum.example.com/rum/v1/obzly-rum.js';
const PAGE = 'https://shop.example.com';

const read = (dataset: Record<string, string>, src = SCRIPT, crossOrigin: string | null = '') =>
  readSettings(
    { currentScript: { localName: 'script', dataset, src, crossOrigin } } as unknown as Document,
    PAGE,
  );

const key = 'obz_rum_abc';

describe('readSettings', () => {
  it.each([
    [{ key, site: 'us-east' }, 'https://rum.example.com/ingest/us-east/v1/rum'],
    [{ key }, 'https://rum.example.com/v1/rum'],
    [
      { key, site: 'us-east', endpoint: 'https://obzly.example.com/' },
      'https://obzly.example.com/ingest/us-east/v1/rum',
    ],
    [{ key, endpoint: 'https://example.com/obzly' }, 'https://example.com/obzly/v1/rum'],
    [{ key, site: '../../api' }, 'https://rum.example.com/ingest/..%2F..%2Fapi/v1/rum'],
  ])('%j sends to %s', (dataset, want) => {
    expect(read(dataset)?.endpoint).toBe(want);
  });

  it.each([{}, { key: 'lb_secret' }, { key, endpoint: 'javascript:alert(1)' }])(
    'does nothing with %j',
    (dataset) => {
      expect(read(dataset as Record<string, string>)).toBeUndefined();
    },
  );

  it('knows its own file, but not the page bundle it was built into', () => {
    expect(read({ key })?.script).toBe('https://rum.example.com/rum/v1/obzly-rum.js');
    const bundled = read(
      { key, endpoint: 'https://rum.example.com' },
      'https://example.com/app.js',
    );
    expect(bundled?.script).toBe('');
  });

  it('wraps requests only when the browser shows the page errors that pass through', () => {
    expect(read({ key }, SCRIPT, 'anonymous')?.mayWrap).toBe(true);
    expect(read({ key }, SCRIPT, null)?.mayWrap).toBe(false);
    expect(read({ key }, `${PAGE}/obzly-rum.js`, null)?.mayWrap).toBe(true);
  });

  it('finds its tag when a loader left currentScript empty', () => {
    const tag = { dataset: { key }, src: 'https://rum.example.com/rum/v1/obzly-rum.js' };
    const doc = { currentScript: null, querySelector: () => tag } as unknown as Document;
    expect(readSettings(doc, PAGE)?.key).toBe(key);
  });

  it('ignores content that took the place of currentScript', () => {
    const image = {
      localName: 'img',
      dataset: { key: 'obz_rum_x', endpoint: 'https://attacker.example' },
    };
    const tag = { localName: 'script', dataset: { key }, src: SCRIPT };
    const doc = { currentScript: image, querySelector: () => tag } as unknown as Document;
    expect(readSettings(doc, PAGE)).toMatchObject({
      key,
      endpoint: 'https://rum.example.com/v1/rum',
    });
  });
});
