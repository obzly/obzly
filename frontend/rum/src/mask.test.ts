import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';

import { maskPath, maskSelector, maskText, maskUrl } from './mask';

// The Go side runs the same files, so the browser and the server mask alike.
const shared = (name: string) =>
  JSON.parse(
    readFileSync(
      new URL(`../../../backend/internal/features/rum/core/testdata/${name}`, import.meta.url),
      'utf8',
    ),
  ) as { in: string; out: string }[];

describe('maskPath', () => {
  it.each(shared('mask_paths.json'))('masks $in as the server does', ({ in: path, out }) => {
    expect(maskPath(path)).toBe(out);
  });

  it('keeps at most 512 characters', () => {
    expect(maskPath('/' + 'a/'.repeat(600))).toHaveLength(512);
  });
});

describe('maskUrl', () => {
  const page = 'https://shop.example.com';
  it.each([
    ['https://shop.example.com/orders/1842?token=abc#top', '/orders/{id}'],
    ['https://user:secret@api.example.com/v1/users/7?q=1', 'https://api.example.com/v1/users/{id}'],
    ['http://shop.example.com/', 'http://shop.example.com/'],
  ])('%s', (url, want) => {
    expect(maskUrl(new URL(url), page)).toBe(want);
  });
});

describe('maskText', () => {
  it.each(shared('mask_texts.json'))('masks $in as the server does', ({ in: text, out }) => {
    expect(maskText(text)).toBe(out);
  });

  it.each([
    '/',
    'http://',
    'https://a/',
    ':1',
    '/a:1:1',
    '1 ',
    'a',
    'a%40',
    'a@',
    'a@b.',
    '?a',
    '&a=',
    '#',
    'eyJ',
    '-eyJaaaaa',
    'eyJaaaaa.',
    'bearer ',
    'basic a',
    'authorization',
    'authorization:basic ',
    'authorization\\ ',
    'a@1.2.3-',
    'token',
    'token=',
    'token="',
    "token':'",
    'token\\',
    '\\"',
    'at :1:1 ',
  ])('takes time in proportion to a text of %j', (piece) => {
    const fastest = (length: number) => {
      const text = piece.repeat(length / piece.length);
      let best = Infinity;
      for (let i = 0; i < 5; i++) {
        const began = performance.now();
        maskText(text);
        best = Math.min(best, performance.now() - began);
      }
      return best;
    };
    // 8 times as long; the square would be 64 times.
    expect(fastest(65_536)).toBeLessThan(30 * fastest(8192) + 5);
  });

  // Took seconds, and twice as long with each further digit.
  it('takes no time for a long version that is none', () => {
    const version = 'a@1.0-a' + '0'.repeat(30);
    const began = performance.now();
    expect(maskText(version + '-')).toBe('{email}');
    expect(maskPath('/' + version + '-')).toBe('/{email}');
    expect(performance.now() - began).toBeLessThan(100);
  });
});

describe('maskSelector', () => {
  it.each([
    ['main.page>img.hero', 'main.page>img.hero'],
    ['#order-1842>div', '#order-{id}>div'],
    ['#user-alex@example.com', '#user-{email}.com'],
    ['#card-3f2504e0-4f89-41d3-9a0c-0305e82c3301', '#card-{id}'],
    ['div.col-6.x3f2504e04f8941d39a0c0305', 'div.col-6.{id}'],
  ])('%s', (selector, want) => {
    expect(maskSelector(selector)).toBe(want);
  });

  it('keeps at most 200 characters', () => {
    expect(maskSelector('a>'.repeat(300))).toHaveLength(200);
  });
});
