import {
  AWS_REGION_FIELD,
  AWS_SOURCE_NAME_FIELD,
  BUCKET_FIELD,
  HTTP_STATUS_SEVERITY,
  PREFIX_FIELD,
  QUEUE_URL_FIELD,
  TEXT_LINES,
  awsCollectorResult,
  copyColumn,
  quotedRegex,
  s3Location,
  s3Receiver,
} from './awsCommon';
import type { DataSourceDefinition } from './types';

// Only the start of a line is matched: AWS adds new columns at the end.
const ALB_LINE_REGEX = [
  '^(?P<type>\\S+) (?P<time>\\S+) (?P<elb>\\S+) \\[?(?P<client>[^\\s\\]]+)\\]?:\\d+ (?P<target>\\S+)',
  ' (?P<request_time>-?[\\d.]+) (?P<target_time>-?[\\d.]+) (?P<response_time>-?[\\d.]+)',
  ' (?P<status>\\S+) (?P<target_status>\\S+) (?P<received>\\d+) (?P<sent>\\d+)',
  ' "(?P<method>\\S+) (?:\\w+://)?(?P<host>\\[[^\\]]+\\]|[^/:? "]*)(?::\\d*)?(?P<path>/[^? "]*)?[^ "]* (?P<protocol>[^"]*)"',
  ' "(?P<user_agent>[^"]*)" \\S+ (?P<tls>\\S+) (?P<target_group>\\S+) "(?P<trace>[^"]*)"',
  ' "(?P<domain>[^"]*)" "[^"]*" \\S+ \\S+ "(?P<actions>[^"]*)" "[^"]*" "(?P<error>[^"]*)"',
].join('');

const column = (attribute: string, name: string) => copyColumn('alb', attribute, name);

// The access-log names Web analytics reads (OpenTelemetry's).
function albProcessorsYaml(sourcePerLoadBalancer: boolean): string {
  const source = sourcePerLoadBalancer
    ? `
      # Each load balancer is its own source in Web analytics.
      - set(log.attributes["obzly_source"], log.attributes["aws.elb.name"])`
    : '';
  return `  transform/alb:
    error_mode: ignore
    log_statements:
      - 'set(log.cache["alb"], ExtractPatterns(log.body, ${quotedRegex(ALB_LINE_REGEX)}))'
      - set(log.time, Time(log.cache["alb"]["time"], "%Y-%m-%dT%H:%M:%S.%fZ"))
${column('client.address', 'client')}
${column('http.request.method', 'method')}
${column('url.path', 'path')}
${column('server.address', 'host')}
${column('server.address', 'domain')}
${column('user_agent.original', 'user_agent')}
${column('tls.protocol.version', 'tls')}
${column('network.protocol.version', 'protocol')}
      - replace_pattern(log.attributes["network.protocol.version"], "^HTTP/", "")
      - set(log.attributes["http.response.status_code"], Int(log.cache["alb"]["status"]))
      - set(log.attributes["http.response.body.size"], Int(log.cache["alb"]["sent"]))
      # Seconds. AWS writes -1 when the request never got an answer.
      - set(log.attributes["aws.elb.target_processing_time"], Double(log.cache["alb"]["target_time"])) where not IsMatch(log.cache["alb"]["target_time"], "^-")
      - set(log.attributes["http.server.request.duration"], Double(log.cache["alb"]["request_time"]) + Double(log.cache["alb"]["target_time"]) + Double(log.cache["alb"]["response_time"])) where not IsMatch(Concat([log.cache["alb"]["request_time"], log.cache["alb"]["target_time"], log.cache["alb"]["response_time"]], " "), "-")
      - set(log.attributes["aws.elb.name"], log.cache["alb"]["elb"])
      - replace_pattern(log.attributes["aws.elb.name"], "^app/([^/]+)/.*", "$$1")
${column('aws.elb.request_type', 'type')}
${column('aws.elb.target', 'target')}
      - set(log.attributes["aws.elb.target_status_code"], Int(log.cache["alb"]["target_status"])) where IsMatch(log.cache["alb"]["target_status"], "^\\\\d+$")
${column('aws.elb.target_group', 'target_group')}
      - replace_pattern(log.attributes["aws.elb.target_group"], "^.*:targetgroup/([^/]+)/.*", "$$1")
${column('aws.elb.actions', 'actions')}
${column('aws.elb.error_reason', 'error')}
${column('aws.elb.trace_id', 'trace')}${source}
${HTTP_STATUS_SEVERITY}`;
}

export const awsAlbDataSource: DataSourceDefinition = {
  id: 'aws-alb',
  name: 'AWS Application Load Balancer',
  category: 'Cloud',
  description: 'Access logs from S3: status, response time and target of each request.',
  fields: [
    {
      ...AWS_REGION_FIELD,
      helpText: 'The load balancer’s region. Its log bucket is always in the same one.',
    },
    BUCKET_FIELD,
    PREFIX_FIELD,
    QUEUE_URL_FIELD,
    {
      ...AWS_SOURCE_NAME_FIELD,
      helpText: 'Left empty, each load balancer is its own source in Web analytics.',
    },
  ],
  build: (ctx) => {
    const region = ctx.fieldValues.region.trim() || 'us-east-1';
    const location = s3Location(region, ctx.fieldValues);
    return awsCollectorResult({
      id: 'aws-alb',
      title: 'AWS Application Load Balancer access logs',
      ctx,
      receiversYaml: s3Receiver(region, location, TEXT_LINES),
      s3: { region, location, format: TEXT_LINES },
      processorsYaml: albProcessorsYaml(!(ctx.fieldValues.sourceName ?? '').trim()),
      logs: { receivers: ['aws_s3'], processors: ['transform/alb'] },
      notes:
        'Turn on access logs in the load balancer’s Attributes first. AWS writes a file every 5 ' +
        'minutes, so requests show up in Logs and Web analytics about that much later.',
    });
  },
};
