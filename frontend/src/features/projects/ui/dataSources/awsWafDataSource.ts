import {
  AWS_REGION_FIELD,
  AWS_SERVICE_NAME_FIELD,
  AWS_SOURCE_NAME_FIELD,
  DROP_CLOUDWATCH_EVENT_ID,
  TEXT_LINES,
  awsCollectorResult,
  cloudWatchLogReceivers,
  copyField,
  deliveryFields,
  listValues,
  quotedRegex,
  readLogGroupsStatements,
  s3Location,
  s3Receiver,
} from './awsCommon';
import type { DataSourceDefinition } from './types';

/**
 * The WAF record's fields copied into log fields, by name: the names Obzly's "Parse JSON
 * messages into fields" would give, so searches and the AWS WAF dashboard preset work the
 * same with that setting on or off.
 */
export const WAF_FIELDS: Record<string, string> = {
  action: '["action"]',
  terminatingRuleId: '["terminatingRuleId"]',
  terminatingRuleType: '["terminatingRuleType"]',
  webaclId: '["webaclId"]',
  httpSourceName: '["httpSourceName"]',
  httpSourceId: '["httpSourceId"]',
  httpRequest_clientIp: '["httpRequest"]["clientIp"]',
  httpRequest_country: '["httpRequest"]["country"]',
  httpRequest_httpMethod: '["httpRequest"]["httpMethod"]',
  httpRequest_httpVersion: '["httpRequest"]["httpVersion"]',
  httpRequest_scheme: '["httpRequest"]["scheme"]',
  httpRequest_host: '["httpRequest"]["host"]',
  httpRequest_uri: '["httpRequest"]["uri"]',
  httpRequest_requestId: '["httpRequest"]["requestId"]',
  ja3Fingerprint: '["ja3Fingerprint"]',
  ja4Fingerprint: '["ja4Fingerprint"]',
  requestBodySize: '["requestBodySize"]',
  oversizeFields: '["oversizeFields"]',
};

/** Headers whose values never leave the collector: sign-ins, and Obzly's own ingest key. */
export const WAF_SECRET_HEADERS = [
  'authorization',
  'cookie',
  'x-api-key',
  'x-obzly-key',
  'proxy-authorization',
];

// A header is {"name":"Cookie","value":"..."} in the record. The value ends at the first quote
// without a backslash, or where a cut-off record does; what follows it is kept.
const SECRET_HEADER_VALUE =
  `("name"\\s*:\\s*"(?i:${WAF_SECRET_HEADERS.join('|')})"\\s*,\\s*"value"\\s*:\\s*")` +
  '(?:[^"\\\\]|\\\\.)*';

const WAF_PROCESSOR_YAML = `  transform/waf:
    error_mode: ignore
    log_statements:
      # The values of headers that hold sign-ins and keys are replaced before anything is stored.
      - 'replace_pattern(log.body, ${quotedRegex(SECRET_HEADER_VALUE)}, "$\${1}REDACTED")'
      - set(log.cache["waf"], ParseJSON(log.body))
      - set(log.time_unix_nano, Int(log.cache["waf"]["timestamp"]) * 1000000) where log.cache["waf"]["timestamp"] != nil
${Object.entries(WAF_FIELDS)
  .map(([name, path]) => copyField(name, `log.cache["waf"]${path}`))
  .join('\n')}
${DROP_CLOUDWATCH_EVENT_ID}
      # Requests WAF stopped are warnings; the rest are info.
      - set(log.severity_text, "info")
      - set(log.severity_number, SEVERITY_NUMBER_INFO)
      - set(log.severity_text, "warn") where IsMatch(log.attributes["action"], "^(BLOCK|CAPTCHA|CHALLENGE)$")
      - set(log.severity_number, SEVERITY_NUMBER_WARN) where log.severity_text == "warn"`;

export const awsWafDataSource: DataSourceDefinition = {
  id: 'aws-waf',
  name: 'AWS WAF',
  category: 'Cloud',
  description: 'Allowed and blocked requests, with the rule, client IP, country and URL of each.',
  fields: [
    {
      ...AWS_REGION_FIELD,
      helpText: 'Where the logs are stored. WAF for CloudFront always logs to us-east-1.',
    },
    ...deliveryFields({
      defaultDelivery: 'cloudwatch',
      logGroupPlaceholder: 'aws-waf-logs-contoso',
      logGroupHelp:
        'WAF log groups always start with aws-waf-logs-. End the name with * to read several.',
    }),
    {
      ...AWS_SERVICE_NAME_FIELD,
      placeholder: 'aws-waf',
      helpText:
        'The service these logs get in Obzly, aws-waf if left empty. Give each account or region ' +
        'its own name when several send to one project (aws-waf-us, aws-waf-eu), so each can have ' +
        'its own dashboard.',
    },
    AWS_SOURCE_NAME_FIELD,
  ],
  build: (ctx) => {
    const { fieldValues } = ctx;
    const region = fieldValues.region.trim() || 'us-east-1';
    const fromS3 = fieldValues.delivery === 's3';
    const location = s3Location(region, fieldValues);
    const logGroups = [fieldValues.logGroup.trim() || 'aws-waf-logs-contoso'];
    const cloudWatch = cloudWatchLogReceivers(region, logGroups, '5m');
    return awsCollectorResult({
      id: 'aws-waf',
      title: 'AWS WAF logs',
      ctx,
      receiversYaml: fromS3 ? s3Receiver(region, location, TEXT_LINES) : cloudWatch.yaml,
      s3: fromS3 ? { region, location, format: TEXT_LINES } : undefined,
      policy: readLogGroupsStatements(region, logGroups, listValues(fieldValues.kmsKeys)),
      processorsYaml: WAF_PROCESSOR_YAML,
      serviceName: fieldValues.serviceName?.trim() || undefined,
      logs: { receivers: fromS3 ? ['aws_s3'] : cloudWatch.ids, processors: ['transform/waf'] },
      notes:
        'WAF logs hold request headers and query strings. This collector replaces the values of the ' +
        `headers ${WAF_SECRET_HEADERS.join(', ')} ` +
        'with REDACTED, but CloudWatch or S3 still has them, and other headers, query strings and ' +
        'the text a rule matched are stored as they are. Redact authorization, cookie, x-api-key (it carries API keys, ' +
        'also Obzly’s) and any other secret in the web ACL’s logging settings too. A logging ' +
        'filter there that keeps only blocked and counted requests cuts the volume a lot. Then ' +
        'search for action=BLOCK, or create the AWS WAF dashboard from Dashboards, Dashboard ' +
        `Presets, for the service ${fieldValues.serviceName?.trim() || 'aws-waf'}.`,
    });
  },
};
