import { METRIC_PROCESSORS_YAML } from './awsCloudWatchDataSource';
import {
  AWS_REGION_FIELD,
  AWS_SOURCE_NAME_FIELD,
  DROP_CLOUDWATCH_EVENT_ID,
  KMS_KEYS_FIELD,
  awsCollectorResult,
  cloudWatchLogReceivers,
  cloudWatchMetricsReceiver,
  listValues,
  readLogGroupsStatements,
  readMetricsStatement,
} from './awsCommon';
import type { DataSourceDefinition } from './types';

// Model invocation logs carry the whole request and response; only their metadata
// (model, caller, tokens, latency) is kept, whatever the project's content setting.
const INVOCATION_PROCESSORS_YAML = `  # silent: ignore logs a warning for every line that starts with { but isn't JSON.
  transform/bedrock_invocations:
    error_mode: silent
    log_statements:
      - 'merge_maps(log.cache, ParseJSON(log.body), "upsert") where IsMatch(log.body, "^\\\\s*\\\\{")'
      - delete_key(log.cache["input"], "inputBodyJson") where log.cache["input"] != nil
      - delete_key(log.cache["output"], "outputBodyJson") where log.cache["output"] != nil
      - flatten(log.cache, "bedrock")
      - merge_maps(log.attributes, log.cache, "upsert") where log.cache["bedrock.schemaType"] == "ModelInvocationLog"
      - set(log.body, Concat(["bedrock.invocation", log.cache["bedrock.modelId"]], " ")) where log.cache["bedrock.schemaType"] == "ModelInvocationLog"
      - set(resource.attributes["service.name"], "amazon-bedrock")
${DROP_CLOUDWATCH_EVENT_ID}`;

export const awsBedrockDataSource: DataSourceDefinition = {
  id: 'aws-bedrock',
  name: 'Amazon Bedrock',
  category: 'AI Tools',
  description:
    'Invocations, tokens, latency, throttles and errors per model from CloudWatch, and who called which model from invocation logs.',
  fields: [
    AWS_REGION_FIELD,
    {
      key: 'invocationLogGroup',
      label: 'Invocation log group (optional)',
      defaultValue: '',
      placeholder: '/aws/bedrock/modelinvocations',
      helpText:
        'Where Bedrock model invocation logging writes, if it is on. Prompts and responses are removed before sending; tokens, latency and the caller are kept.',
    },
    KMS_KEYS_FIELD,
    {
      key: 'metricLimit',
      label: 'Most metrics',
      defaultValue: '200',
      helpText:
        'Each combination of a metric and a model counts as one. AWS charges for each one read.',
    },
    AWS_SOURCE_NAME_FIELD,
  ],
  build: (ctx) => {
    const { fieldValues } = ctx;
    const region = fieldValues.region.trim() || 'us-east-1';
    const logGroup = fieldValues.invocationLogGroup?.trim();
    const limit = Math.max(1, Math.floor(Number(fieldValues.metricLimit)) || 200);
    const logs = cloudWatchLogReceivers(region, logGroup ? [logGroup] : [], '2m');
    const metricsId = 'aws_cloudwatch/bedrock';
    const hasLogs = logs.ids.length > 0;

    return awsCollectorResult({
      id: 'aws-bedrock',
      title: 'Amazon Bedrock',
      ctx,
      receiversYaml: [cloudWatchMetricsReceiver(metricsId, region, 'AWS/Bedrock', limit), logs.yaml]
        .filter(Boolean)
        .join('\n\n'),
      policy: [
        readMetricsStatement(),
        ...(hasLogs
          ? readLogGroupsStatements(region, [logGroup!], listValues(fieldValues.kmsKeys))
          : []),
      ],
      processorsYaml: [METRIC_PROCESSORS_YAML, hasLogs ? INVOCATION_PROCESSORS_YAML : '']
        .filter(Boolean)
        .join('\n'),
      logs: { receivers: logs.ids, processors: ['transform/bedrock_invocations'] },
      metrics: { receivers: [metricsId], processors: ['transform/cloudwatch_metrics'] },
      serviceName: 'amazon-bedrock',
      notes:
        'Then create a dashboard from the Amazon Bedrock template. Metrics are 10 minutes behind, ' +
        'because AWS publishes them late.' +
        (hasLogs
          ? ' Invocation logs arrive as bedrock.invocation messages with bedrock_modelId, ' +
            'bedrock_identity_arn and token fields.'
          : ' For who called which model, turn on model invocation logging to CloudWatch Logs ' +
            '(Bedrock → Settings) and enter its log group here.'),
    });
  },
};
