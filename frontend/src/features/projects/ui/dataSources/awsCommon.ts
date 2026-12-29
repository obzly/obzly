// Shared building blocks for the AWS data sources: a collector reads the logs
// from CloudWatch Logs (polling) or S3 (through an SQS queue of new files), or
// takes them from Amazon Data Firehose, and sends them to Obzly. No resource_detection here: the machine the collector
// runs on isn't where these logs come from.
import {
  BATCH_PROCESSOR_YAML,
  COLLECTOR_IMAGE,
  FILE_STORAGE_DIR,
  MEMORY_LIMITER_PROCESSOR_YAML,
  SOURCE_NAME_FIELD,
  blankLinesFilterYaml,
  diskQueueNote,
  extensionsYaml,
  otlpHttpExporterYaml,
  serviceExtensionsYaml,
  sourceNameAttributeYaml,
} from './otelCollectorCommon';
import type {
  DataSourceBuildContext,
  DataSourceConfigFile,
  DataSourceConfigResult,
  DataSourceField,
} from './types';

export const AWS_REGION_FIELD: DataSourceField = {
  key: 'region',
  label: 'AWS region',
  defaultValue: 'us-east-1',
};

export const AWS_SOURCE_NAME_FIELD: DataSourceField = {
  ...SOURCE_NAME_FIELD,
  placeholder: 'e.g. contoso-prod',
  helpText:
    'Shown as the source in the ingestion status. Useful when you collect from several accounts.',
};

/** For logs that don't say which service wrote them. */
export const AWS_SERVICE_NAME_FIELD: DataSourceField = {
  key: 'serviceName',
  label: 'Service name (optional)',
  defaultValue: '',
  placeholder: 'contoso-orders',
  helpText:
    'The service these logs get in Obzly. Left empty, CloudWatch logs are named after their log group.',
};

const FROM_S3 = { key: 'delivery', value: 's3' };
const FROM_CLOUDWATCH = { key: 'delivery', value: 'cloudwatch' };

// Region, account and name: the generated policies are built from them.
const QUEUE_URL_PATTERN = /^https:\/\/sqs\.([a-z0-9-]+)\.[^/]+\/(\d{12})\/([\w-]+)$/;

export const BUCKET_FIELD: DataSourceField = {
  key: 'bucket',
  label: 'S3 bucket',
  defaultValue: '',
  required: true,
  placeholder: 'contoso-logs',
};

export const PREFIX_FIELD: DataSourceField = {
  key: 'prefix',
  label: 'Folder in the bucket (optional)',
  defaultValue: '',
  placeholder: 'AWSLogs/123456789012/',
  helpText: 'Only files under this folder are read. Set it when the bucket also holds other files.',
};

export const QUEUE_URL_FIELD: DataSourceField = {
  key: 'queueUrl',
  label: 'SQS queue URL',
  defaultValue: '',
  required: true,
  validate: (value) =>
    QUEUE_URL_PATTERN.test(value)
      ? undefined
      : 'Use the queue’s full URL, like https://sqs.us-east-1.amazonaws.com/123456789012/obzly-logs',
  placeholder: 'https://sqs.us-east-1.amazonaws.com/123456789012/obzly-logs',
  helpText:
    'A standard queue, used only for this, that the bucket notifies about new files. The generated files include its access policy.',
};

// An alias doesn't work here: policies match keys by their own ARN.
const KMS_KEY_ARN_PATTERN = /^arn:aws[a-z-]*:kms:[a-z0-9-]+:\d{12}:key\/[\w-]+$/;

/** For log groups encrypted with a customer's own KMS keys. */
export const KMS_KEYS_FIELD: DataSourceField = {
  key: 'kmsKeys',
  label: 'KMS key ARN (optional)',
  defaultValue: '',
  validate: (value) =>
    listValues(value).every((arn) => KMS_KEY_ARN_PATTERN.test(arn))
      ? undefined
      : 'Use the key’s full ARN, like arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab',
  placeholder: 'arn:aws:kms:us-east-1:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab',
  helpText:
    'Only for log groups encrypted with your own KMS key: the collector can’t read them without it. Separate several with commas.',
};

/** Copies a value to a log attribute; a missing one would become an empty attribute. */
export function copyField(attribute: string, source: string): string {
  return `      - set(log.attributes["${attribute}"], ${source}) where ${source} != nil`;
}

// CloudWatch's own event id, which would hide an `id` in the log's message.
export const DROP_CLOUDWATCH_EVENT_ID = `      - delete_key(log.attributes, "id")`;

/** Copies a column of an access log line, unless AWS wrote "-" for no value. */
export function copyColumn(cache: string, attribute: string, name: string): string {
  const column = `log.cache["${cache}"]["${name}"]`;
  return `      - set(log.attributes["${attribute}"], ${column}) where not IsMatch(${column}, "^-?$")`;
}

export const HTTP_STATUS_SEVERITY = `      - set(log.severity_text, "info")
      - set(log.severity_number, SEVERITY_NUMBER_INFO)
      - set(log.severity_text, "warn") where log.attributes["http.response.status_code"] >= 400
      - set(log.severity_number, SEVERITY_NUMBER_WARN) where log.severity_text == "warn"
      - set(log.severity_text, "error") where log.attributes["http.response.status_code"] >= 500
      - set(log.severity_number, SEVERITY_NUMBER_ERROR) where log.severity_text == "error"`;

/** /aws/lambda/contoso-orders is contoso-orders. */
export const SERVICE_FROM_LOG_GROUP = `      - set(resource.attributes["service.name"], resource.attributes["cloudwatch.log.group.name"]) where resource.attributes["service.name"] == nil
      - replace_pattern(resource.attributes["service.name"], "^/(aws/[^/]+|ecs)/", "")`;

/** A regex in a collector statement, which is itself a single-quoted YAML string. */
export function quotedRegex(regex: string): string {
  return JSON.stringify(regex).replace(/'/g, "''");
}

const ISO_TIME =
  '(?P<date>\\d{4}-\\d{2}-\\d{2})[T ](?P<time>\\d{2}:\\d{2}:\\d{2}(?:[.,]\\d+)?) ?(?P<zone>Z|[+-]\\d{2}:?\\d{2})';

// These logs can be hours old when they arrive, so their own time matters. Only
// a time with its zone is used: guessing one could be hours off.
const LINE_TIME_STATEMENTS = `      - 'set(log.cache["at"], ExtractPatterns(log.body, ${quotedRegex(`^[\\s\\["(]*${ISO_TIME}`)}))'
      - 'set(log.cache["at"], ExtractPatterns(log.body, ${quotedRegex(`"(?:@timestamp|timestamp|eventTime|datetime|time|ts)"\\s*:\\s*"${ISO_TIME}"`)})) where log.cache["at"]["date"] == nil'
      - replace_pattern(log.cache["at"]["zone"], ":", "")
      - replace_pattern(log.cache["at"]["zone"], "Z", "+0000")
      - set(log.time, Time(Concat([log.cache["at"]["date"], "T", log.cache["at"]["time"], log.cache["at"]["zone"]], ""), "%Y-%m-%dT%H:%M:%S%z")) where log.cache["at"]["date"] != nil
      # Obzly refuses logs from the future; these get their time of arrival.
      - set(log.time_unix_nano, 0) where log.time > Now()`;

/** Logs of any kind: what's in them, and how their time and service are found. */
export interface AwsLogFormat {
  extension: string;
  extensionYaml: string;
  processor: string;
  processorYaml: string;
  /** The logs name their own service when none is entered. */
  hasService?: boolean;
}

const LINES_PROCESSOR = {
  processor: 'transform/lines',
  processorYaml: `  # silent: ignore logs a warning for every line whose time can't be read.
  transform/lines:
    error_mode: silent
    log_statements:
${LINE_TIME_STATEMENTS}`,
};

/** One log per line. */
export const LINES_FORMAT: AwsLogFormat = {
  extension: 'text_encoding',
  extensionYaml: `  text_encoding:
    encoding: utf8
    unmarshaling_separator: "\\r?\\n"`,
  ...LINES_PROCESSOR,
};

/** JSON objects, whatever is between them, or one array of them. */
export function jsonFormat(array: boolean): AwsLogFormat {
  return {
    extension: 'json_log_encoding',
    extensionYaml: `  json_log_encoding:
    array_mode: ${array}
    # Keeps long ids exact.
    parse_ints: true`,
    processor: 'transform/json',
    processorYaml: `  # silent: ignore logs a warning for every log whose time can't be read.
  transform/json:
    error_mode: silent
    log_statements:
      - set(log.body, String(log.body)) where IsMap(log.body)
${LINE_TIME_STATEMENTS}`,
  };
}

/** What a CloudWatch Logs subscription filter sends: logs with their group and stream. */
export const SUBSCRIPTION_FORMAT: AwsLogFormat = {
  extension: 'aws_logs_encoding',
  extensionYaml: `  aws_logs_encoding:
    format: cloudwatch`,
  processor: 'transform/log_group',
  // The names the CloudWatch source gives.
  processorYaml: `  transform/log_group:
    error_mode: ignore
    log_statements:
      - set(resource.attributes["cloudwatch.log.group.name"], resource.attributes["aws.log.group.names"][0]) where resource.attributes["aws.log.group.names"] != nil
      - set(resource.attributes["cloudwatch.log.stream"], resource.attributes["aws.log.stream.names"][0]) where resource.attributes["aws.log.stream.names"] != nil
      - delete_key(resource.attributes, "aws.log.group.names")
      - delete_key(resource.attributes, "aws.log.stream.names")
${SERVICE_FROM_LOG_GROUP}`,
  hasService: true,
};

/** The entered service name, the logs' own (false), or the source's id. */
export function awsServiceName(
  fieldValues: Record<string, string>,
  format: AwsLogFormat,
): string | false | undefined {
  const entered = (fieldValues.serviceName ?? '').trim();
  return entered || (format.hasService ? false : undefined);
}

/** Where the logs are read from, with each choice's own fields. */
export function deliveryFields(options: {
  defaultDelivery: 'cloudwatch' | 's3';
  logGroupPlaceholder: string;
  logGroupHelp?: string;
}): DataSourceField[] {
  return [
    {
      key: 'delivery',
      label: 'Read the logs from',
      defaultValue: options.defaultDelivery,
      options: [
        { value: 'cloudwatch', label: 'CloudWatch Logs' },
        { value: 's3', label: 'S3 (best for a lot of logs)' },
      ],
    },
    {
      key: 'logGroup',
      label: 'Log group',
      defaultValue: '',
      required: true,
      placeholder: options.logGroupPlaceholder,
      helpText: options.logGroupHelp,
      showWhen: FROM_CLOUDWATCH,
    },
    { ...KMS_KEYS_FIELD, showWhen: FROM_CLOUDWATCH },
    { ...BUCKET_FIELD, showWhen: FROM_S3 },
    { ...PREFIX_FIELD, showWhen: FROM_S3 },
    { ...QUEUE_URL_FIELD, showWhen: FROM_S3 },
  ];
}

/** User text as a YAML string; `$` is escaped from the collector's own expansion. */
export function yamlString(value: string): string {
  return JSON.stringify(value.replace(/\$/g, '$$$$'));
}

/** A comma-separated field's entries, without blanks and repeats. */
export function listValues(value: string | undefined): string[] {
  const entries = (value ?? '').split(/[,\n]/).map((entry) => entry.trim());
  return [...new Set(entries.filter(Boolean))];
}

interface LogGroupReceivers {
  yaml: string;
  ids: string[];
}

/** One receiver for the named groups, and one per name ending in `*` (a prefix). */
// Named statistics: without them the receiver sends Summary metrics, which
// Obzly doesn't store.
export function cloudWatchMetricsReceiver(
  id: string,
  region: string,
  namespace: string,
  limit: number,
): string {
  return `  ${id}:
    region: ${yamlString(region)}
    metrics:
      collection_interval: 5m
      period: 5m
      delay: 10m
      discovery:
        limit: ${limit}
        filters:
          namespace: ${yamlString(namespace)}
        stats: [Average, Maximum, Sum]`;
}

export function cloudWatchLogReceivers(
  region: string,
  logGroups: string[],
  delay: string,
): LogGroupReceivers {
  const receiver = (id: string, groups: string) => `  ${id}:
    region: ${yamlString(region)}
    # Remembers how far it has read, so a restart neither skips nor re-sends logs.
    storage: file_storage
    logs:
      poll_interval: 1m
      # The first start reads this far back. A longer stop than this loses logs,
      # because an older saved position is ignored.
      initial_lookback: 24h
      # Logs can reach CloudWatch late. Reading this far behind keeps them from
      # being skipped, and they arrive in Obzly that much later.
      delay: ${delay}
      groups:
${groups}`;

  const names = logGroups.filter((group) => !group.endsWith('*'));
  const prefixes = logGroups.filter((group) => group.endsWith('*'));
  const receivers: { id: string; yaml: string }[] = [];
  if (names.length > 0) {
    const id = 'aws_cloudwatch/logs';
    const entries = names.map((name) => `          ${yamlString(name)}: {}`).join('\n');
    receivers.push({ id, yaml: receiver(id, `        named:\n${entries}`) });
  }
  prefixes.forEach((group, index) => {
    const id = `aws_cloudwatch/logs_prefix_${index + 1}`;
    const prefix = group.slice(0, -1);
    const filter = prefix ? `\n          prefix: ${yamlString(prefix)}` : '';
    receivers.push({
      id,
      yaml: receiver(id, `        autodiscover:\n          limit: 200${filter}`),
    });
  });
  return { yaml: receivers.map((r) => r.yaml).join('\n\n'), ids: receivers.map((r) => r.id) };
}

/** The files a source writes to S3, without .gz, and the extension that reads them. */
export interface S3FileFormat {
  /** Empty for files of any name. */
  suffix: string;
  extension: string;
  extensionYaml: string;
  /** Files without a .gz or .zst ending are compressed with gzip too. */
  gzip?: boolean;
}

/** One log per line. */
export const TEXT_LINES: S3FileFormat = {
  suffix: '.log',
  extension: LINES_FORMAT.extension,
  extensionYaml: LINES_FORMAT.extensionYaml,
};

/** The S3 receiver for new files of one format. */
export function s3Receiver(region: string, from: S3Location, format: S3FileFormat): string {
  return `  aws_s3:
    s3downloader:
      region: ${yamlString(region)}
      s3_bucket: ${yamlString(from.bucket)}
      s3_prefix: ${yamlString(from.prefix)}${format.gzip ? '\n      decompression: gzip' : ''}
    sqs:
      region: ${yamlString(from.queueRegion)}
      queue_url: ${yamlString(from.queueUrl)}
      # Keeps a file reserved while it's being read; a failed one is retried.
      visibility_timeout_seconds: 300
    encodings:
      - extension: ${format.extension}
        suffix: "${format.suffix}"`;
}

export interface S3Location {
  bucket: string;
  prefix: string;
  queueUrl: string;
  queueRegion: string;
  queueArn: string;
  accountId: string;
}

export function s3Location(region: string, fieldValues: Record<string, string>): S3Location {
  const bucket = fieldValues.bucket.trim() || 'contoso-logs';
  const queueUrl =
    fieldValues.queueUrl.trim() || `https://sqs.${region}.amazonaws.com/123456789012/obzly-logs`;
  const parts = QUEUE_URL_PATTERN.exec(queueUrl);
  const queueRegion = parts?.[1] ?? region;
  const accountId = parts?.[2] ?? '123456789012';
  return {
    bucket,
    prefix: fieldValues.prefix.trim().replace(/^\/+/, ''),
    queueUrl,
    queueRegion,
    accountId,
    queueArn: `arn:${awsPartition(queueRegion)}:sqs:${queueRegion}:${accountId}:${parts?.[3] ?? 'obzly-logs'}`,
  };
}

function awsPartition(region: string): string {
  if (region.startsWith('cn-')) return 'aws-cn';
  if (region.startsWith('us-gov-')) return 'aws-us-gov';
  return 'aws';
}

interface PolicyStatement {
  Sid: string;
  Effect: 'Allow';
  Principal?: Record<string, string>;
  Action: string | string[];
  Resource: string | string[];
  Condition?: Record<string, Record<string, string>>;
}

function policyFile(filename: string, statements: PolicyStatement[]): DataSourceConfigFile {
  return {
    filename,
    language: 'json',
    content: `${JSON.stringify({ Version: '2012-10-17', Statement: statements }, null, 2)}\n`,
  };
}

// AWS documents that this call is checked against the plain name, and older
// policies end in :*. Both are allowed; a name ending in * covers both.
function logGroupArns(region: string, group: string): string[] {
  const arn = `arn:${awsPartition(region)}:logs:${region}:*:log-group:${group}`;
  return group.endsWith('*') ? [arn] : [arn, `${arn}:*`];
}

export function readLogGroupsStatements(
  region: string,
  logGroups: string[],
  kmsKeys: string[],
): PolicyStatement[] {
  const statements: PolicyStatement[] = [
    {
      Sid: 'ReadLogGroups',
      Effect: 'Allow',
      Action: 'logs:FilterLogEvents',
      Resource: logGroups.flatMap((group) => logGroupArns(region, group)),
    },
  ];
  if (logGroups.some((group) => group.endsWith('*'))) {
    statements.push({
      Sid: 'FindLogGroups',
      Effect: 'Allow',
      Action: 'logs:DescribeLogGroups',
      Resource: '*',
    });
  }
  if (kmsKeys.length > 0) {
    statements.push({
      Sid: 'DecryptLogGroups',
      Effect: 'Allow',
      Action: 'kms:Decrypt',
      Resource: kmsKeys,
      // Only for reading logs, not for anything else the keys protect.
      Condition: { StringEquals: { 'kms:ViaService': `logs.${region}.amazonaws.com` } },
    });
  }
  return statements;
}

export function readMetricsStatement(): PolicyStatement {
  return {
    Sid: 'ReadMetrics',
    Effect: 'Allow',
    Action: ['cloudwatch:ListMetrics', 'cloudwatch:GetMetricData'],
    Resource: '*',
  };
}

function readS3Statements(region: string, from: S3Location): PolicyStatement[] {
  return [
    {
      Sid: 'ReadLogFiles',
      Effect: 'Allow',
      Action: 's3:GetObject',
      Resource: `arn:${awsPartition(region)}:s3:::${from.bucket}/${from.prefix}*`,
    },
    {
      Sid: 'ReadQueue',
      Effect: 'Allow',
      Action: ['sqs:ReceiveMessage', 'sqs:DeleteMessage', 'sqs:ChangeMessageVisibility'],
      Resource: from.queueArn,
    },
  ];
}

// Lets the bucket, and only this one, announce its new files on the queue.
function queuePolicyFile(region: string, from: S3Location): DataSourceConfigFile {
  return policyFile('sqs-queue-policy.json', [
    {
      Sid: 'BucketNotifications',
      Effect: 'Allow',
      Principal: { Service: 's3.amazonaws.com' },
      Action: 'sqs:SendMessage',
      Resource: from.queueArn,
      Condition: {
        ArnLike: { 'aws:SourceArn': `arn:${awsPartition(region)}:s3:::${from.bucket}` },
      },
    },
  ]);
}

interface AwsConfig {
  /** The catalog id: the service's name, and how the ingestion status knows the source. */
  id: string;
  title: string;
  ctx: DataSourceBuildContext;
  receiversYaml: string;
  /** Set when the logs come from S3. */
  s3?: { region: string; location: S3Location; format: S3FileFormat };
  /** Set when AWS sends the logs to the collector. */
  push?: { format: AwsLogFormat };
  policy?: PolicyStatement[];
  /** The processors between memory_limiter and resource, and their order. */
  processorsYaml: string;
  logs?: { receivers: string[]; processors: string[] };
  metrics?: { receivers: string[]; processors: string[] };
  keepsBlankLines?: boolean;
  /** Instead of the id; false when the logs' own service names are kept. */
  serviceName?: string | false;
}

/** The collector config, and whether it keeps a read position on disk. */
export function awsCollectorConfig(config: AwsConfig): { yaml: string; storesPosition: boolean } {
  const { id, ctx, s3, push } = config;
  const format = s3?.format ?? push?.format;
  const hasLogs = (config.logs?.receivers.length ?? 0) > 0;
  const filtersBlankLines = hasLogs && !config.keepsBlankLines;
  // Only CloudWatch Logs needs a place for its read position: SQS keeps S3's.
  const storesPosition = hasLogs && !format;
  const extensions = extensionsYaml({
    fileStorageDir: storesPosition ? FILE_STORAGE_DIR : undefined,
    // A load balancer in front of the collector checks it.
    healthCheckEndpoint: push ? '0.0.0.0:13133' : undefined,
  });
  const serviceName =
    config.serviceName === false
      ? ''
      : `
      - key: service.name
        value: ${config.serviceName ? yamlString(config.serviceName) : id}
        action: upsert`;
  const pipeline = (name: string, p?: { receivers: string[]; processors: string[] }) =>
    p && p.receivers.length > 0
      ? `
    ${name}:
      receivers: [${p.receivers.join(', ')}]
      processors: [${['memory_limiter', ...(name === 'logs' && filtersBlankLines ? ['filter/blank_lines'] : []), ...p.processors, 'resource', 'batch'].join(', ')}]
      exporters: [otlp_http]`
      : '';

  // Copies of a collector share a queue or Firehose's requests, but not a read position.
  const yaml = `# Obzly OpenTelemetry Collector config for ${config.title}.${
    format ? '' : '\n# Run one copy only: a second one would send everything twice.'
  }

receivers:
${config.receiversYaml}

processors:
${MEMORY_LIMITER_PROCESSOR_YAML}
${BATCH_PROCESSOR_YAML}
${filtersBlankLines ? `${blankLinesFilterYaml()}\n` : ''}${config.processorsYaml}
  resource:
    attributes:
      - key: cloud.provider
        value: aws
        action: upsert
      - key: obzly_data_source
        value: ${id}
        action: upsert${serviceName}${sourceNameAttributeYaml(ctx.fieldValues)}

${extensions}${format ? `\n${format.extensionYaml}` : ''}

exporters:
${otlpHttpExporterYaml(ctx.baseUrl, { diskQueue: storesPosition })}

service:
${format ? `  extensions: [health_check, ${format.extension}]` : serviceExtensionsYaml(storesPosition)}
  pipelines:${pipeline('logs', config.logs)}${pipeline('metrics', config.metrics)}
`;
  return { yaml, storesPosition };
}

export function numberedSteps(steps: string[]): string {
  return steps.map((step, index) => `${index + 1}. ${step}`).join('\n');
}

/** The config of a collector that reads from AWS, its Compose service and the policies it needs. */
export function awsCollectorResult(
  // `notes`: what to do in AWS and Obzly, after the steps these sources share.
  config: AwsConfig & { notes: string },
): DataSourceConfigResult {
  const { id, ctx, s3 } = config;
  const { yaml: collectorYaml, storesPosition } = awsCollectorConfig(config);

  const composeYaml = `services:
  obzly-${id}:
    image: ${COLLECTOR_IMAGE}
    container_name: obzly-${id}
    restart: unless-stopped${
      storesPosition
        ? `
    # The volume below belongs to root, which the image doesn't run as by default.
    user: "0:0"`
        : ''
    }
    command: ["--config=/etc/otel/config.yaml"]
    environment:
      OBZLY_API_KEY: "${ctx.apiKey}"
      # Taken from your shell or an .env file. Leave them unset on EC2, ECS or
      # EKS with an IAM role, which is the better choice.
      AWS_ACCESS_KEY_ID:
      AWS_SECRET_ACCESS_KEY:
      AWS_SESSION_TOKEN:
    volumes:
      - ./otel-collector-config.yaml:/etc/otel/config.yaml:ro${
        storesPosition
          ? `
      - obzly-${id}-storage:/var/lib/otelcol

volumes:
  obzly-${id}-storage:`
          : ''
      }
`;

  const policy = s3 ? readS3Statements(s3.region, s3.location) : (config.policy ?? []);
  const files: DataSourceConfigFile[] = [
    { filename: 'otel-collector-config.yaml', language: 'yaml', content: collectorYaml },
    { filename: 'docker-compose.yml', language: 'yaml', content: composeYaml },
    policyFile('iam-policy.json', policy),
  ];
  const steps: string[] = [];
  if (s3) {
    files.push(queuePolicyFile(s3.region, s3.location));
    const folder = s3.location.prefix ? ` with the prefix ${s3.location.prefix}` : '';
    steps.push(
      'In AWS, give the SQS queue the access policy in sqs-queue-policy.json, then add an event ' +
        `notification to the bucket (Properties → Event notifications) for "All object create events"${folder} ` +
        'that goes to this queue. Only files that arrive after that are read.',
    );
  }
  steps.push(
    'Attach iam-policy.json to the role or user the collector runs as' +
      (s3 ? ', and add kms:Decrypt if the bucket or queue uses its own KMS key.' : '.') +
      (storesPosition && !ctx.fieldValues.kmsKeys?.trim()
        ? ' If a log group is encrypted with your own KMS key, go back and enter its ARN first: ' +
          'the policy then lets the collector decrypt it.'
        : ''),
    'Save the first two files next to each other and run: docker compose up -d --force-recreate ' +
      '(so it also picks up a changed config). On EC2 with a ' +
      'role, set the instance metadata hop limit to 2 so the container can use it.' +
      (storesPosition
        ? ` The first start also reads the last 24 hours of logs. ${diskQueueNote()}`
        : ''),
    config.notes,
  );

  return {
    filename: files[0].filename,
    language: files[0].language,
    content: files[0].content,
    files,
    instructions: numberedSteps(steps),
  };
}
