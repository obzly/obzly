import { describe, expect, it } from 'vitest';
import { parse } from 'yaml';

import { awsAlbDataSource } from './awsAlbDataSource';
import { awsBedrockDataSource } from './awsBedrockDataSource';
import { awsCloudTrailDataSource } from './awsCloudTrailDataSource';
import { awsCloudWatchDataSource } from './awsCloudWatchDataSource';
import { awsFirehoseDataSource } from './awsFirehoseDataSource';
import { awsS3AccessDataSource } from './awsS3AccessDataSource';
import { awsS3FilesDataSource } from './awsS3FilesDataSource';
import { WAF_SECRET_HEADERS, awsWafDataSource } from './awsWafDataSource';
import type { DataSourceDefinition } from './types';

const CTX = { baseUrl: 'https://obzly.example.com', apiKey: 'obz_test_key' };
const QUEUE = 'https://sqs.eu-west-1.amazonaws.com/123456789012/contoso-logs';
const FROM_S3 = { delivery: 's3', region: 'eu-west-1', bucket: 'contoso-logs', queueUrl: QUEUE };

function build(source: DataSourceDefinition, values: Record<string, string>) {
  const defaults = Object.fromEntries(source.fields.map((f) => [f.key, f.defaultValue]));
  const result = source.build({ ...CTX, fieldValues: { ...defaults, ...values } });
  const file = (name: string) => result.files?.find((f) => f.filename === name)?.content;
  return {
    result,
    config: parse(file('otel-collector-config.yaml')!),
    text: file('otel-collector-config.yaml')!,
    compose: file('docker-compose.yml')!,
    policy: JSON.parse(file('iam-policy.json') ?? '{}'),
    queuePolicy: file('sqs-queue-policy.json'),
  };
}

describe('AWS data sources', () => {
  it('Test_AwsWaf_FromCloudWatch_ReadsOnlyItsLogGroup', () => {
    const { config, policy, queuePolicy, compose } = build(awsWafDataSource, {
      logGroup: 'aws-waf-logs-contoso',
    });
    const receiver = config.receivers['aws_cloudwatch/logs'];
    expect(receiver.logs.groups.named).toEqual({ 'aws-waf-logs-contoso': {} });
    expect(receiver.storage).toBe('file_storage');
    expect(receiver.logs.delay).toBe('5m');
    // A saved position older than this is ignored, so a short one loses logs.
    expect(receiver.logs.initial_lookback).toBe('24h');
    expect(policy.Statement).toHaveLength(1);
    // AWS checks FilterLogEvents against the plain name.
    expect(policy.Statement[0].Resource).toEqual([
      'arn:aws:logs:us-east-1:*:log-group:aws-waf-logs-contoso',
      'arn:aws:logs:us-east-1:*:log-group:aws-waf-logs-contoso:*',
    ]);
    expect(queuePolicy).toBeUndefined();
    expect(compose).toContain('obzly-aws-waf-storage:/var/lib/otelcol');
  });

  it('Test_AwsSources_FromS3_GiveThePoliciesOfTheQueueAndBucket', () => {
    for (const source of [
      awsWafDataSource,
      awsAlbDataSource,
      awsCloudTrailDataSource,
      awsS3AccessDataSource,
      awsS3FilesDataSource,
    ]) {
      const { config, policy, queuePolicy, compose } = build(source, {
        ...FROM_S3,
        prefix: '/AWSLogs/',
      });
      expect(config.receivers.aws_s3.sqs.queue_url, source.id).toBe(QUEUE);
      expect(config.receivers.aws_s3.s3downloader.s3_prefix, source.id).toBe('AWSLogs/');
      expect(config.service.extensions, source.id).toContain(
        config.receivers.aws_s3.encodings[0].extension,
      );
      expect(policy.Statement[0].Resource).toBe('arn:aws:s3:::contoso-logs/AWSLogs/*');
      expect(policy.Statement[1].Resource).toBe('arn:aws:sqs:eu-west-1:123456789012:contoso-logs');
      const [send] = JSON.parse(queuePolicy!).Statement;
      expect(send.Condition.ArnLike['aws:SourceArn']).toBe('arn:aws:s3:::contoso-logs');
      expect(compose, source.id).not.toContain('user:');
    }
  });

  it('Test_AwsLogGroups_WithTheirOwnKmsKey_AddDecryptForThatKeyOnly', () => {
    const key = 'arn:aws:kms:eu-west-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab';
    for (const source of [awsWafDataSource, awsCloudTrailDataSource, awsCloudWatchDataSource]) {
      const values = {
        region: 'eu-west-1',
        delivery: 'cloudwatch',
        logGroup: 'contoso',
        logGroups: 'contoso',
      };
      const decrypt = (kmsKeys: string) =>
        build(source, { ...values, kmsKeys }).policy.Statement.filter(
          (s: { Action: string }) => s.Action === 'kms:Decrypt',
        );
      expect(decrypt(''), source.id).toEqual([]);
      expect(decrypt(`${key}, ${key}`), source.id).toEqual([
        {
          Sid: 'DecryptLogGroups',
          Effect: 'Allow',
          Action: 'kms:Decrypt',
          Resource: [key],
          Condition: { StringEquals: { 'kms:ViaService': 'logs.eu-west-1.amazonaws.com' } },
        },
      ]);

      const reminder = 'encrypted with your own KMS key';
      expect(build(source, values).result.instructions, source.id).toContain(reminder);
      const { result } = build(source, { ...values, kmsKeys: key });
      expect(result.instructions, source.id).not.toContain(reminder);

      const field = source.fields.find((f) => f.key === 'kmsKeys')!;
      expect(field.validate!(`${key}, ${key}`), source.id).toBeUndefined();
      for (const bad of ['1234abcd', key.replace(/key\/.*/, 'alias/contoso'), `${key}, x`]) {
        expect(field.validate!(bad), bad).toContain('full ARN');
      }
    }
  });

  it('Test_AwsPolicies_InOtherPartitions_UseTheirArns', () => {
    const { policy } = build(awsWafDataSource, {
      region: 'us-gov-west-1',
      logGroup: 'aws-waf-logs-contoso',
    });
    expect(policy.Statement[0].Resource[0]).toMatch(/^arn:aws-us-gov:logs:us-gov-west-1:/);
  });

  it('Test_AwsCloudWatch_NamesPrefixesAndNamespaces_EachGetAReceiver', () => {
    const { config, policy } = build(awsCloudWatchDataSource, {
      logGroups: '/ecs/orders, /aws/lambda/*, /ecs/orders',
      namespaces: 'AWS/RDS',
      metricLimit: 'many',
    });
    expect(Object.keys(config.receivers)).toEqual([
      'aws_cloudwatch/logs',
      'aws_cloudwatch/logs_prefix_1',
      'aws_cloudwatch/metrics_1',
    ]);
    expect(config.receivers['aws_cloudwatch/logs_prefix_1'].logs.groups.autodiscover.prefix).toBe(
      '/aws/lambda/',
    );
    // Without named statistics the receiver sends Summary metrics, which Obzly skips.
    const discovery = config.receivers['aws_cloudwatch/metrics_1'].metrics.discovery;
    expect(discovery.stats).toEqual(['Average', 'Maximum', 'Sum']);
    expect(discovery.limit).toBe(100);
    expect(policy.Statement[0].Resource).toEqual([
      'arn:aws:logs:us-east-1:*:log-group:/ecs/orders',
      'arn:aws:logs:us-east-1:*:log-group:/ecs/orders:*',
      'arn:aws:logs:us-east-1:*:log-group:/aws/lambda/*',
    ]);
    expect(policy.Statement.map((s: { Sid: string }) => s.Sid)).toEqual([
      'ReadLogGroups',
      'FindLogGroups',
      'ReadMetrics',
    ]);
  });

  it('Test_AwsCloudWatch_MetricsOnly_HasNoLogsPipelineOrStorage', () => {
    const { config, compose } = build(awsCloudWatchDataSource, {
      logGroups: '',
      namespaces: 'AWS/RDS',
    });
    expect(Object.keys(config.service.pipelines)).toEqual(['metrics']);
    expect(config.extensions.file_storage).toBeUndefined();
    expect(compose).not.toContain('volumes:\n  obzly');
  });

  it('Test_AwsSources_CopiedFields_SkipMissingValues', () => {
    // A missing value would otherwise be stored as an empty attribute.
    for (const source of [awsWafDataSource, awsCloudTrailDataSource]) {
      const { text } = build(source, { ...FROM_S3, delivery: 'cloudwatch', logGroup: 'contoso' });
      const copies = text.split('\n').filter((l) => /set\(log\.attributes.*log\.cache/.test(l));
      expect(copies.length, source.id).toBeGreaterThan(5);
      for (const line of copies) expect(line).toContain('!= nil');
    }
  });

  it('Test_AwsCloudTrail_NullResponseElements_AreReplacedBeforeUse', () => {
    const { text } = build(awsCloudTrailDataSource, {
      delivery: 'cloudwatch',
      logGroup: 'contoso',
    });
    const guard = text.indexOf('set(log.cache["event"]["responseElements"], {})');
    expect(guard).toBeGreaterThan(0);
    expect(guard).toBeLessThan(text.indexOf('["responseElements"]["ConsoleLogin"]'));
  });

  it('Test_AwsAlb_WithoutASourceName_UsesEachLoadBalancers', () => {
    const own = 'set(log.attributes["obzly_source"]';
    expect(build(awsAlbDataSource, FROM_S3).text).toContain(own);
    expect(build(awsAlbDataSource, { ...FROM_S3, sourceName: 'edge' }).text).not.toContain(own);
  });

  it('Test_AwsQueueUrl_IsCheckedBeforeGenerating', () => {
    const field = awsAlbDataSource.fields.find((f) => f.key === 'queueUrl')!;
    expect(field.required).toBe(true);
    expect(field.validate!(QUEUE)).toBeUndefined();
    for (const bad of ['contoso-logs', 'arn:aws:sqs:eu-west-1:123456789012:contoso-logs']) {
      expect(field.validate!(bad), bad).toContain('full URL');
    }
  });

  it('Test_AwsFields_InjectedQuotes_StayInsideTheString', () => {
    const { config } = build(awsWafDataSource, { logGroup: 'a": {}\n  b${env:HOME}' });
    expect(Object.keys(config.receivers['aws_cloudwatch/logs'].logs.groups.named)).toEqual([
      'a": {}\n  b$${env:HOME}',
    ]);
  });

  it('Test_AwsS3AccessLogs_FilesWithoutAnEnding_AreRead', () => {
    const { config, text } = build(awsS3AccessDataSource, FROM_S3);
    expect(config.receivers.aws_s3.encodings).toEqual([{ extension: 'text_encoding', suffix: '' }]);
    expect(text).toContain('X-Amz-Signature');
    expect(text).toContain('log.attributes["obzly_source"], log.attributes["aws.s3.bucket"]');
  });

  it('Test_AwsS3AccessLogs_LinePattern_ReadsUnescapedQuotesAndEmptyColumns', () => {
    const { config } = build(awsS3AccessDataSource, FROM_S3);
    const statement = (config.processors['transform/s3_access'].log_statements as string[]).find(
      (s) => s.includes('ExtractPatterns'),
    )!;
    const pattern = JSON.parse(statement.slice(statement.indexOf('"^'), -2)) as string;
    const regex = new RegExp(pattern.replace(/\(\?P</g, '(?<'));
    const hostId = 's9lzHYrFp76ZVxRcpX9+5cjAnEH2ROuNkd2BHfIa6UkFVdtjf5mKR3/eTPFvsiP=';
    const start = 'abc contoso-site [06/Feb/2026:00:00:38 +0000] 192.0.2.3 - R1';

    const quoted = regex.exec(
      `${start} WEBSITE.GET.OBJECT a.html "GET /a.html?q="x" HTTP/1.1" 404 NoSuchKey 297 - 38 - ` +
        `"http://www.example.com/"a"" "Mozilla/5.0 "x" - 1" - ${hostId} - - - www.example.com - - - -`,
    )?.groups;
    expect(quoted).toMatchObject({ method: 'GET', path: '/a.html', protocol: '1.1' });
    expect(quoted).toMatchObject({ status: '404', user_agent: 'Mozilla/5.0 "x" - 1' });
    expect(quoted).toMatchObject({
      referer: 'http://www.example.com/"a"',
      host: 'www.example.com',
    });

    const lifecycle = regex.exec(
      `${start} S3.EXPIRE.OBJECT old.log "-" - - - 15 - - "-" "-" - ${hostId} - - - - - - - -`,
    )?.groups;
    expect(lifecycle).toMatchObject({ operation: 'S3.EXPIRE.OBJECT', status: '-', size: '15' });
    expect(lifecycle?.method).toBeUndefined();
  });

  it('Test_AwsS3Files_EachFormat_UsesItsDecoder', () => {
    const decoder = (format: string) => {
      const { config } = build(awsS3FilesDataSource, { ...FROM_S3, format });
      const { encodings, s3downloader } = config.receivers.aws_s3;
      return {
        ...config.extensions[encodings[0].extension],
        decompression: s3downloader.decompression,
      };
    };
    expect(decoder('lines')).toMatchObject({ encoding: 'utf8' });
    expect(decoder('json')).toMatchObject({ array_mode: false, parse_ints: true });
    expect(decoder('json-array')).toMatchObject({ array_mode: true, parse_ints: true });
    // Firehose stores CloudWatch's gzip data under names without .gz.
    expect(decoder('cloudwatch')).toEqual({ format: 'cloudwatch', decompression: 'gzip' });
  });

  it('Test_AwsProcessors_ThatGuessWhatALineHolds_LogNoWarningPerLine', () => {
    for (const [format, processor] of [
      ['lines', 'transform/lines'],
      ['json', 'transform/json'],
    ]) {
      const { config } = build(awsS3FilesDataSource, { ...FROM_S3, format });
      expect(config.processors[processor].error_mode, format).toBe('silent');
    }
    const { config } = build(awsBedrockDataSource, { invocationLogGroup: 'contoso-bedrock' });
    expect(config.processors['transform/bedrock_invocations'].error_mode).toBe('silent');
  });

  it('Test_AwsServiceName_OnlyCloudWatchLogsNameTheirOwn', () => {
    const service = (format: string, serviceName = '') => {
      const { config } = build(awsS3FilesDataSource, { ...FROM_S3, format, serviceName });
      const attributes = config.processors.resource.attributes as { key: string; value: string }[];
      return attributes.find((a) => a.key === 'service.name')?.value;
    };
    expect(service('lines')).toBe('aws-s3');
    expect(service('cloudwatch')).toBeUndefined();
    expect(service('cloudwatch', 'contoso-orders')).toBe('contoso-orders');
  });

  it('Test_AwsFirehose_ChecksTheKeyAndOnlyCaddyIsPublic', () => {
    const values = { host: 'firehose.example.com' };
    const included = build(awsFirehoseDataSource, values);
    expect(included.config.receivers.awsfirehose.access_key).toBe('${env:OBZLY_API_KEY}');
    const services = parse(included.compose).services;
    expect(services['obzly-aws-firehose'].ports).toBeUndefined();
    expect(services.caddy.command).toContain('firehose.example.com');
    expect(included.result.files).toHaveLength(2);

    const own = parse(build(awsFirehoseDataSource, { ...values, https: 'own' }).compose).services;
    expect(own.caddy).toBeUndefined();
    expect(own['obzly-aws-firehose'].ports).toEqual(['4433:4433', '13133:13133']);
  });

  it('Test_AwsFirehose_HostName_IsCheckedBeforeGenerating', () => {
    const field = awsFirehoseDataSource.fields.find((f) => f.key === 'host')!;
    expect(field.validate!('firehose.example.com')).toBeUndefined();
    for (const bad of ['https://firehose.example.com', 'firehose.example.com/x', '10.0.0.1', 'x']) {
      expect(field.validate!(bad), bad).toContain('host name');
    }
  });

  it('Test_AwsWaf_ServiceName_IsAwsWafUnlessEntered', () => {
    const serviceOf = (serviceName: string) => {
      const { config, text } = build(awsWafDataSource, { logGroup: 'contoso', serviceName });
      const attributes = config.processors.resource.attributes as { key: string; value: string }[];
      return { value: attributes.find((a) => a.key === 'service.name')?.value, text };
    };
    expect(serviceOf('').value).toBe('aws-waf');
    expect(serviceOf('  ').text).toBe(serviceOf('').text);
    expect(serviceOf('').text).toContain('value: aws-waf\n');
    expect(serviceOf(' aws-waf-eu ').value).toBe('aws-waf-eu');
    expect(serviceOf('a": b ${env:HOME}').value).toBe('a": b $${env:HOME}');
  });

  it('Test_AwsWaf_SecretHeaders_AreReplacedInsideTheRecord', () => {
    const { config, result } = build(awsWafDataSource, { logGroup: 'contoso' });
    const [statement] = config.processors['transform/waf'].log_statements as string[];
    const [pattern, replacement] = JSON.parse(
      `[${statement.slice('replace_pattern(log.body, '.length, -1)}]`,
    ) as string[];
    expect(replacement).toBe('$${1}REDACTED');
    // RE2's (?i:...) written for JavaScript.
    const names = WAF_SECRET_HEADERS.join('|');
    expect(pattern).toContain(`(?i:${names})`);
    const anyCase = names.replace(/[a-z]/g, (c) => `[${c}${c.toUpperCase()}]`);
    const regex = new RegExp(pattern.replace(`(?i:${names})`, `(?:${anyCase})`), 'g');
    const redact = (text: string) => text.replace(regex, '$1REDACTED');

    const headers = [
      { name: 'Host', value: 'shop.example.com' },
      { name: 'X-Api-Key', value: 'obz_"quoted"\\' },
      { name: 'cookie', value: 'a=1; b="x\\"y"' },
      { name: 'AUTHORIZATION', value: '' },
      { name: 'Proxy-Authorization', value: 'Basic é\n' },
      { name: 'x-obzly-key', value: 'k' },
      { name: 'x-api-key-id', value: 'kept' },
      { name: 'User-Agent', value: 'says "name":"cookie","value":"z"' },
    ];
    const record = { action: 'BLOCK', httpRequest: { headers, uri: '/v1/logs' } };
    const secret = new Set(WAF_SECRET_HEADERS);
    const want = headers.map((h) =>
      secret.has(h.name.toLowerCase()) ? { ...h, value: 'REDACTED' } : h,
    );
    for (const indent of [undefined, 2]) {
      const got = JSON.parse(redact(JSON.stringify(record, null, indent)));
      expect(got).toEqual({ ...record, httpRequest: { ...record.httpRequest, headers: want } });
    }
    // A record cut off inside the value.
    expect(redact('{"name":"cookie","value":"sess=ab')).toBe('{"name":"cookie","value":"REDACTED');
    expect(result.instructions).toContain('x-api-key');
    expect(result.instructions).toContain('the text a rule matched');
  });
});
