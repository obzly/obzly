import {
  AWS_REGION_FIELD,
  AWS_SOURCE_NAME_FIELD,
  DROP_CLOUDWATCH_EVENT_ID,
  type S3FileFormat,
  awsCollectorResult,
  cloudWatchLogReceivers,
  copyField,
  deliveryFields,
  listValues,
  readLogGroupsStatements,
  s3Location,
  s3Receiver,
} from './awsCommon';
import type { DataSourceDefinition } from './types';

// A file is one JSON document of many events. This decoder streams it;
// unrolling the document instead copies all of it once per event.
const TRAIL_FILES: S3FileFormat = {
  suffix: '.json',
  extension: 'aws_logs_encoding',
  extensionYaml: `  aws_logs_encoding:
    format: cloudtrail`,
};

const attribute = (name: string) => `log.attributes["${name}"]`;

// CloudTrail's own names, and where the decoder puts their values.
const DECODED_EVENT: [string, string][] = [
  ['eventVersion', attribute('aws.cloudtrail.event_version')],
  ['eventID', attribute('aws.cloudtrail.event_id')],
  // Both in one value: ec2.amazonaws.com/StartInstances.
  ['eventName', attribute('rpc.method')],
  ['eventSource', attribute('rpc.method')],
  ['eventType', attribute('rpc.system.name')],
  ['eventCategory', attribute('aws.event.category')],
  ['apiVersion', attribute('aws.cloudtrail.api_version')],
  ['requestID', attribute('aws.request_id')],
  ['sharedEventID', attribute('aws.shared_event_id')],
  ['awsRegion', 'resource.attributes["cloud.region"]'],
  ['recipientAccountId', 'resource.attributes["cloud.account.id"]'],
  ['sourceIPAddress', attribute('source.address')],
  ['userAgent', attribute('user_agent.original')],
  ['readOnly', attribute('aws.event.read_only')],
  ['managementEvent', attribute('aws.event.management')],
  ['errorCode', attribute('aws.error.code')],
  ['errorMessage', attribute('aws.error.message')],
  ['requestParameters', attribute('aws.request.parameters')],
  ['responseElements', attribute('aws.response.elements')],
  ['additionalEventData', attribute('aws.cloudtrail.additional_event_data')],
  ['insightDetails', attribute('aws.insight_details')],
  ['resources', attribute('aws.resources')],
];
const SESSION = 'aws.user_identity.session_context';
const DECODED_IDENTITY: [string, string][] = [
  ['type', attribute('aws.principal.type')],
  ['principalId', attribute('aws.principal.id')],
  ['arn', attribute('aws.principal.arn')],
  ['accountId', attribute('aws.user_identity.account_id')],
  ['accessKeyId', attribute('aws.access_key.id')],
  ['userName', attribute('user.name')],
  ['invokedBy', attribute('aws.user_identity.invoked_by')],
];
const DECODED_ISSUER: [string, string][] = [
  ['type', attribute(`${SESSION}.issuer.type`)],
  ['arn', attribute(`${SESSION}.issuer.arn`)],
  ['accountId', attribute(`${SESSION}.issuer.account_id`)],
  ['userName', attribute(`${SESSION}.issuer.user_name`)],
];
const DECODED_SESSION: [string, string][] = [
  ['mfaAuthenticated', attribute(`${SESSION}.attributes.mfa_authenticated`)],
  ['creationDate', attribute(`${SESSION}.attributes.creation_date`)],
];

const rebuild = (map: string, fields: [string, string][]) =>
  [
    `      - set(log.cache["${map}"], {})`,
    ...fields.map(
      ([name, source]) =>
        `      - set(log.cache["${map}"]["${name}"], ${source}) where ${source} != nil`,
    ),
  ].join('\n');

// The decoder gives attributes and no message. Put the event back together as
// its JSON, so S3 and CloudWatch Logs give the same logs.
const REBUILD_PROCESSORS_YAML = `  # Digest files hold no events.
  filter/cloudtrail_events:
    error_mode: ignore
    logs:
      log_record:
        - log.attributes["aws.cloudtrail.event_id"] == nil
  transform/cloudtrail_events:
    error_mode: ignore
    log_statements:
${rebuild('event', DECODED_EVENT)}
      - replace_pattern(log.cache["event"]["eventName"], "^.*/", "")
      - replace_pattern(log.cache["event"]["eventSource"], "/.*$", "")
      - set(log.cache["event"]["eventTime"], FormatTime(log.time, "%Y-%m-%dT%H:%M:%SZ"))
${rebuild('identity', DECODED_IDENTITY)}
${rebuild('issuer', DECODED_ISSUER)}
${rebuild('session', DECODED_SESSION)}
      - set(log.cache["identity"]["sessionContext"], {"sessionIssuer":log.cache["issuer"], "attributes":log.cache["session"]}) where Len(log.cache["issuer"]) > 0 or Len(log.cache["session"]) > 0
      - set(log.cache["event"]["userIdentity"], log.cache["identity"])
      - set(log.body, String(log.cache["event"]))
      - delete_matching_keys(log.attributes, ".*")
`;

const FIELDS = [
  'eventName',
  'eventSource',
  'eventType',
  'eventCategory',
  'eventID',
  'awsRegion',
  'recipientAccountId',
  'sourceIPAddress',
  'userAgent',
  'readOnly',
  'errorCode',
  'errorMessage',
];
const IDENTITY_FIELDS = ['type', 'arn', 'userName', 'accountId', 'invokedBy'];

// The field names Obzly's "Parse JSON messages into fields" would give, so
// searches work the same with that setting on or off.
const CLOUDTRAIL_PROCESSOR_YAML = `  transform/cloudtrail:
    error_mode: ignore
    log_statements:
      - set(log.cache["event"], ParseJSON(log.body))
      - set(log.time, Time(log.cache["event"]["eventTime"], "%Y-%m-%dT%H:%M:%SZ")) where log.cache["event"]["eventTime"] != nil
${FIELDS.map((f) => copyField(f, `log.cache["event"]["${f}"]`)).join('\n')}
${IDENTITY_FIELDS.map((f) => copyField(`userIdentity_${f}`, `log.cache["event"]["userIdentity"]["${f}"]`)).join('\n')}
${copyField('userIdentity_sessionContext_sessionIssuer_userName', 'log.cache["event"]["userIdentity"]["sessionContext"]["sessionIssuer"]["userName"]')}
      # Often null, which can't be looked into.
      - set(log.cache["event"]["responseElements"], {}) where log.cache["event"]["responseElements"] == nil
${copyField('responseElements_ConsoleLogin', 'log.cache["event"]["responseElements"]["ConsoleLogin"]')}
${DROP_CLOUDWATCH_EVENT_ID}
      # Failed calls and failed console sign-ins are warnings; the rest are info.
      - set(log.severity_text, "info")
      - set(log.severity_number, SEVERITY_NUMBER_INFO)
      - set(log.severity_text, "warn") where log.attributes["errorCode"] != nil or log.attributes["responseElements_ConsoleLogin"] == "Failure"
      - set(log.severity_number, SEVERITY_NUMBER_WARN) where log.severity_text == "warn"`;

export const awsCloudTrailDataSource: DataSourceDefinition = {
  id: 'aws-cloudtrail',
  name: 'AWS CloudTrail',
  category: 'Cloud',
  description: 'Who did what in your AWS account: API calls, console sign-ins and denied requests.',
  fields: [
    { ...AWS_REGION_FIELD, helpText: 'The region of the log group or the bucket.' },
    ...deliveryFields({
      defaultDelivery: 's3',
      logGroupPlaceholder: 'aws-cloudtrail-logs-123456789012-abcd1234',
      logGroupHelp: 'The one set in the trail’s CloudWatch Logs settings.',
    }),
    AWS_SOURCE_NAME_FIELD,
  ],
  build: (ctx) => {
    const { fieldValues } = ctx;
    const region = fieldValues.region.trim() || 'us-east-1';
    const fromS3 = fieldValues.delivery === 's3';
    const location = s3Location(region, fieldValues);
    const logGroups = [fieldValues.logGroup.trim() || 'aws-cloudtrail-logs-contoso'];
    // CloudTrail delivers events minutes after they happened, but CloudWatch
    // stamps them with their time of arrival, so none count as late.
    const cloudWatch = cloudWatchLogReceivers(region, logGroups, '5m');
    return awsCollectorResult({
      id: 'aws-cloudtrail',
      title: 'AWS CloudTrail',
      ctx,
      receiversYaml: fromS3 ? s3Receiver(region, location, TRAIL_FILES) : cloudWatch.yaml,
      s3: fromS3 ? { region, location, format: TRAIL_FILES } : undefined,
      policy: readLogGroupsStatements(region, logGroups, listValues(fieldValues.kmsKeys)),
      processorsYaml: (fromS3 ? REBUILD_PROCESSORS_YAML : '') + CLOUDTRAIL_PROCESSOR_YAML,
      // The decoded events have no message yet, so blank lines aren't filtered.
      keepsBlankLines: fromS3,
      logs: {
        receivers: fromS3 ? ['aws_s3'] : cloudWatch.ids,
        processors: [
          ...(fromS3 ? ['filter/cloudtrail_events', 'transform/cloudtrail_events'] : []),
          'transform/cloudtrail',
        ],
      },
      notes:
        'Events show up several minutes after they happen, because CloudTrail delivers them late. ' +
        'Then search for eventName=ConsoleLogin, or errorCode=AccessDenied for denied requests.',
    });
  },
};
