import { describe, expect, it } from 'vitest';
import { parse } from 'yaml';

import { apacheDataSource } from './apacheDataSource';
import { envoyDataSource } from './envoyDataSource';
import { haproxyDataSource } from './haproxyDataSource';
import { iisDataSource } from './iisDataSource';
import { mongodbDataSource } from './mongodbDataSource';
import { nginxDataSource } from './nginxDataSource';
import { traefikDataSource } from './traefikDataSource';
import type { DataSourceDefinition } from './types';

interface Operator {
  type: string;
  regex?: string;
  parse_from?: string;
  overwrite_text?: boolean;
}

const operatorsOf = (source: DataSourceDefinition): Record<string, Operator[] | undefined> => {
  const { content } = source.build({
    baseUrl: 'https://obzly.example.com',
    apiKey: 'test-key',
    fieldValues: Object.fromEntries(source.fields.map((f) => [f.key, f.defaultValue])),
  });
  const config = parse(content) as { receivers: Record<string, { operators?: Operator[] }> };
  return Object.fromEntries(
    Object.entries(config.receivers).map(([name, receiver]) => [name, receiver?.operators]),
  );
};

const patterns = (source: DataSourceDefinition, receiver: string): RegExp[] =>
  (operatorsOf(source)[receiver] ?? [])
    .filter((o) => o.type === 'regex_parser')
    .map((o) => new RegExp((o.regex ?? '').replace(/\(\?P</g, '(?<')));

describe('the level of a status code', () => {
  it.each([
    ['Nginx', nginxDataSource],
    ['Apache', apacheDataSource],
    ['HAProxy', haproxyDataSource],
    ['Traefik', traefikDataSource],
    ['Envoy', envoyDataSource],
    ['IIS', iisDataSource],
    ['MongoDB', mongodbDataSource],
  ])('is sent as a level name, not as the code (%s)', (_, source) => {
    const codes = Object.values(operatorsOf(source))
      .flatMap((operators) => operators ?? [])
      .filter((o) => o.type === 'severity_parser' && !/\.level$/.test(o.parse_from ?? ''));
    expect(codes).toHaveLength(1);
    // Obzly takes the text first, and stores "502" as info.
    expect(codes[0].overwrite_text).toBe(true);
  });
});

describe('the HAProxy pattern', () => {
  const [time, request] = patterns(haproxyDataSource, 'file_log');

  it('reads what Web analytics needs from an httplog line', () => {
    const line =
      'Nov 18 10:14:14 lb-1 haproxy[14389]: 198.51.100.7:33317 [18/Nov/2026:10:14:14.655] http-in ' +
      'static/srv1 10/0/30/69/109 200 2750 - - ---- 1/1/1/1/0 0/0 {shop.example.com} {} "GET /cart?x=1 HTTP/1.1"';
    expect(time.exec(line)?.groups?.time).toBe('Nov 18 10:14:14');
    expect(request.exec(line)?.groups).toEqual({
      remote_addr: '198.51.100.7',
      duration_ms: '109',
      status: '200',
      bytes_sent: '2750',
      method: 'GET',
      path: '/cart?x=1',
      protocol: 'HTTP/1.1',
    });
  });

  it('keeps the time of lines that are no request', () => {
    const line =
      'Nov 18 10:14:14 lb-1 haproxy[14389]: Server static/srv1 is DOWN, reason: timeout.';
    expect(time.exec(line)?.groups?.time).toBe('Nov 18 10:14:14');
    expect(request.exec(line)).toBeNull();
  });
});

describe('the Nginx pattern', () => {
  const [access] = patterns(nginxDataSource, 'file_log/access');
  const combined =
    '10.0.3.7 - - [18/Nov/2026:10:14:14 +0000] "GET / HTTP/1.1" 200 512 "-" "Mozilla/5.0"';

  it('reads the forwarded address when the format ends with it', () => {
    expect(access.exec(`${combined} "198.51.100.7"`)?.groups?.http_x_forwarded_for).toBe(
      '198.51.100.7',
    );
    expect(access.exec(combined)?.groups?.user_agent).toBe('Mozilla/5.0');
  });

  it('reads the request time at the end, with or without the length before it', () => {
    for (const end of [' 0.250', ' 512 0.250', ' "198.51.100.7" 0.250', ' "-" 512 0.250']) {
      expect(access.exec(combined + end)?.groups?.request_time, end).toBe('0.250');
    }
    // A whole number alone can be the request length.
    expect(access.exec(`${combined} 512`)?.groups?.request_time).toBeUndefined();
  });
});

describe('the Apache pattern', () => {
  const [access] = patterns(apacheDataSource, 'file_log/access');
  const common = '198.51.100.7 - - [18/Nov/2026:10:14:14 +0000] "GET / HTTP/1.1" 200 512';

  it('reads the referrer, browser and request time when they are logged', () => {
    expect(
      access.exec(`${common} "https://example.com/" "Mozilla/5.0" 250000`)?.groups,
    ).toMatchObject({
      status: '200',
      bytes_sent: '512',
      referer: 'https://example.com/',
      user_agent: 'Mozilla/5.0',
      request_time_us: '250000',
    });
    expect(access.exec(`${common} "-" "Mozilla/5.0"`)?.groups?.user_agent).toBe('Mozilla/5.0');
    expect(access.exec(common)?.groups?.bytes_sent).toBe('512');
  });
});
