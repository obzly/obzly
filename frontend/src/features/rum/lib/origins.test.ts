import { describe, expect, it } from 'vitest';

import { parseSites } from './origins';

describe('parseSites', () => {
  it('splits one text into sites, trimmed and without repeats', () => {
    expect(
      parseSites(' https://shop.example.com,https://www.example.com , ,https://shop.example.com/'),
    ).toEqual({ sites: ['https://shop.example.com', 'https://www.example.com'], problems: [] });
    expect(parseSites('')).toEqual({ sites: [], problems: [] });
  });

  // The same cases as the server's NormalizeOrigin (rum/core/origin_test.go).
  it.each([
    ['HTTPS://WWW.Example.com:443', 'https://www.example.com'],
    ['https://*.example.com', 'https://*.example.com'],
    ['https://shop.example.com:8443', 'https://shop.example.com:8443'],
    ['http://localhost:3000', 'http://localhost:3000'],
    ['http://localhost:80', 'http://localhost'],
    ['http://127.0.0.1:5173', 'http://127.0.0.1:5173'],
    ['https://bücher.example', 'https://xn--bcher-kva.example'],
    ['https://*.bücher.example', 'https://*.xn--bcher-kva.example'],
  ])('reads %s', (entry, site) => {
    expect(parseSites(entry)).toEqual({ sites: [site], problems: [] });
  });

  it.each([
    ['*', 'Start it with https://'],
    ['null', 'Start it with https://'],
    ['example.com', 'Start it with https://'],
    ['ftp://example.com', 'Start it with https://'],
    ['javascript:alert(1)', 'Start it with https://'],
    ['https://', "This isn't a valid address"],
    ['https://example.com:99999', "This isn't a valid address"],
    ['https://-example.com', "This isn't a valid address"],
    ['https://example.com.', "This isn't a valid address"],
    ['https://example.com/shop', 'Leave out everything after the host name'],
    ['https://example.com?x=1', 'Leave out everything after the host name'],
    ['https://user@example.com', 'Leave out the user name'],
    ['http://www.example.com', 'Use https:// (http is only for localhost)'],
    ['http://*.localhost', 'Use https:// (http is only for localhost)'],
    ['https://*.com', 'Name a domain after the *, as in https://*.example.com'],
    ['https://*', 'A * can only stand for the first part, as in https://*.example.com'],
    ['https://*example.com', 'A * can only stand for the first part, as in https://*.example.com'],
    [
      'https://www.*.example.com',
      'A * can only stand for the first part, as in https://*.example.com',
    ],
  ])('refuses %s', (entry, message) => {
    expect(parseSites(entry)).toEqual({ sites: [], problems: [{ site: entry, message }] });
  });

  it('names each wrong site and keeps the right ones', () => {
    const { sites, problems } = parseSites(
      'https://shop.example.com, www.example.com, https://a/b',
    );
    expect(sites).toEqual(['https://shop.example.com']);
    expect(problems.map((problem) => problem.site)).toEqual(['www.example.com', 'https://a/b']);
  });

  it('refuses a wildcard where the server does', () => {
    expect(parseSites('https://*.example.com', false).problems).toHaveLength(1);
  });
});
