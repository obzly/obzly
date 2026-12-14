import {
  AWS_REGION_FIELD,
  AWS_SOURCE_NAME_FIELD,
  BUCKET_FIELD,
  HTTP_STATUS_SEVERITY,
  LINES_FORMAT,
  PREFIX_FIELD,
  QUEUE_URL_FIELD,
  type S3FileFormat,
  awsCollectorResult,
  copyColumn,
  quotedRegex,
  s3Location,
  s3Receiver,
} from './awsCommon';
import type { DataSourceDefinition } from './types';

// S3 names these files without an ending.
const ACCESS_LOG_FILES: S3FileFormat = {
  suffix: '',
  extension: LINES_FORMAT.extension,
  extensionYaml: LINES_FORMAT.extensionYaml,
};

// S3 doesn't escape quotes in the URL, referrer and user agent, so a client can
// write what looks like the next columns. A URL has no spaces, and a user agent
// is only over where a host id follows. New columns are added at the end.
const S3_LINE_REGEX = [
  '^\\S+ (?P<bucket>\\S+) \\[(?P<time>[^\\]]+)\\] (?P<client>\\S+) (?P<requester>\\S+) (?P<request_id>\\S+)',
  ' (?P<operation>\\S+) (?P<key>\\S+)',
  ' (?:"-"|-|"(?P<method>[A-Z]+) (?P<path>[^? "]*)\\S*(?: HTTP/(?P<protocol>[\\d.]+))?")',
  ' (?P<status>\\d{3}|-) (?P<error>\\S+) (?P<sent>\\d+|-) (?P<size>\\d+|-) (?P<total>\\d+|-) (?P<turnaround>\\d+|-)',
  ' (?:-|"(?P<referer>.*?)") (?:-|"(?P<user_agent>.*?)") \\S+ (?:[\\w+/=]{16,}|-) (?P<signature>SigV\\w+|-)',
  ' \\S+ (?P<auth>AuthHeader|QueryString|-) (?P<host>\\S+) (?P<tls>\\S+)',
].join('');

const column = (attribute: string, name: string) => copyColumn('s3', attribute, name);
const number = (attribute: string, name: string, value: string) =>
  `      - set(log.attributes["${attribute}"], ${value}) where IsMatch(log.cache["s3"]["${name}"], "^\\\\d+$")`;

// The access-log names Web analytics reads (OpenTelemetry's).
function accessProcessorsYaml(sourcePerBucket: boolean): string {
  const source = sourcePerBucket
    ? `
      # Each bucket is its own source in Web analytics.
      - set(log.attributes["obzly_source"], log.attributes["aws.s3.bucket"])`
    : '';
  return `  transform/s3_access:
    error_mode: ignore
    log_statements:
      # Whoever has a presigned URL can use it until it expires.
      - replace_pattern(log.body, "(?i)([?&](?:X-Amz-Signature|X-Amz-Security-Token|Signature)=)[^& \\"]+", "$\${1}REDACTED")
      - 'set(log.cache["s3"], ExtractPatterns(log.body, ${quotedRegex(S3_LINE_REGEX)}))'
      - set(log.time, Time(log.cache["s3"]["time"], "%d/%b/%Y:%H:%M:%S %z"))
${column('client.address', 'client')}
${column('http.request.method', 'method')}
${column('url.path', 'path')}
${column('server.address', 'host')}
${column('user_agent.original', 'user_agent')}
${column('http.request.header.referer', 'referer')}
${column('network.protocol.version', 'protocol')}
${column('tls.protocol.version', 'tls')}
${number('http.response.status_code', 'status', 'Int(log.cache["s3"]["status"])')}
${number('http.response.body.size', 'sent', 'Int(log.cache["s3"]["sent"])')}
      # Seconds; AWS writes milliseconds.
${number('http.server.request.duration', 'total', 'Double(log.cache["s3"]["total"]) / 1000.0')}
${number('aws.s3.turnaround_time', 'turnaround', 'Double(log.cache["s3"]["turnaround"]) / 1000.0')}
${column('aws.s3.bucket', 'bucket')}
${column('aws.s3.key', 'key')}
${column('aws.s3.operation', 'operation')}
${column('aws.s3.requester', 'requester')}
${column('aws.s3.error_code', 'error')}
${number('aws.s3.object_size', 'size', 'Int(log.cache["s3"]["size"])')}
${column('aws.s3.signature_version', 'signature')}
${column('aws.s3.auth_type', 'auth')}
${column('aws.request_id', 'request_id')}${source}
${HTTP_STATUS_SEVERITY}`;
}

export const awsS3AccessDataSource: DataSourceDefinition = {
  id: 'aws-s3-access',
  name: 'AWS S3 access logs',
  category: 'Cloud',
  description: 'Who read, wrote or deleted what in your buckets, with the status of each request.',
  fields: [
    {
      ...AWS_REGION_FIELD,
      helpText: 'The region of your buckets. Their access logs are always stored in the same one.',
    },
    {
      ...BUCKET_FIELD,
      label: 'S3 bucket with the access logs',
      helpText: 'The target bucket in Server access logging, not the bucket being logged.',
    },
    { ...PREFIX_FIELD, placeholder: 's3-access/' },
    QUEUE_URL_FIELD,
    {
      ...AWS_SOURCE_NAME_FIELD,
      helpText: 'Left empty, each logged bucket is its own source in Web analytics.',
    },
  ],
  build: (ctx) => {
    const region = ctx.fieldValues.region.trim() || 'us-east-1';
    const location = s3Location(region, ctx.fieldValues);
    return awsCollectorResult({
      id: 'aws-s3-access',
      title: 'AWS S3 access logs',
      ctx,
      receiversYaml: s3Receiver(region, location, ACCESS_LOG_FILES),
      s3: { region, location, format: ACCESS_LOG_FILES },
      processorsYaml: accessProcessorsYaml(!(ctx.fieldValues.sourceName ?? '').trim()),
      logs: { receivers: ['aws_s3'], processors: ['transform/s3_access'] },
      notes:
        'Turn on Server access logging in the properties of each bucket you want to see, with a ' +
        'separate bucket as the target. AWS delivers these logs up to a few hours late, and may ' +
        'miss some; for a complete record of changes, use CloudTrail.',
    });
  },
};
