import {
  AWS_REGION_FIELD,
  AWS_SOURCE_NAME_FIELD,
  DROP_CLOUDWATCH_EVENT_ID,
  KMS_KEYS_FIELD,
  SERVICE_FROM_LOG_GROUP,
  awsCollectorResult,
  cloudWatchLogReceivers,
  listValues,
  readLogGroupsStatements,
  readMetricsStatement,
  yamlString,
} from './awsCommon';
import type { DataSourceDefinition } from './types';

const DEFAULT_LIMIT = 100;

const LOG_PROCESSORS_YAML = `  # The service is the log group's name without AWS's own prefix:
  # /aws/lambda/contoso-orders is contoso-orders.
  transform/log_group:
    error_mode: ignore
    log_statements:
${SERVICE_FROM_LOG_GROUP}
${DROP_CLOUDWATCH_EVENT_ID}`;

const METRIC_PROCESSORS_YAML = `  # AWS/EC2's CPUUtilization becomes AWS_EC2_CPUUtilization, with a label per
  # dimension (InstanceId) and stat.
  transform/cloudwatch_metrics:
    error_mode: ignore
    metric_statements:
      - replace_pattern(metric.name, "^amazonaws\\\\.com/", "")
      - merge_maps(datapoint.attributes, datapoint.attributes["Dimensions"], "upsert") where IsMap(datapoint.attributes["Dimensions"])
      - delete_key(datapoint.attributes, "Dimensions")
      - delete_key(datapoint.attributes, "MetricName")
      - delete_key(datapoint.attributes, "Namespace")
      - set(resource.attributes["service.name"], "aws-cloudwatch") where resource.attributes["service.name"] == nil`;

// Named statistics: without them the receiver sends Summary metrics, which
// Obzly doesn't store.
function metricsReceiver(id: string, region: string, namespace: string, limit: number): string {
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

export const awsCloudWatchDataSource: DataSourceDefinition = {
  id: 'aws-cloudwatch',
  name: 'AWS CloudWatch',
  category: 'Cloud',
  description: 'Any log group (Lambda, ECS, RDS, API Gateway) and the metrics of AWS services.',
  fields: [
    AWS_REGION_FIELD,
    {
      key: 'logGroups',
      label: 'Log groups',
      defaultValue: '/aws/lambda/*',
      placeholder: '/aws/lambda/*, /ecs/contoso-orders',
      helpText:
        'Separated by commas. End a name with * to read every group that starts with it. Leave empty for metrics only.',
    },
    KMS_KEYS_FIELD,
    {
      key: 'namespaces',
      label: 'Metric namespaces',
      defaultValue: '',
      placeholder: 'AWS/ApplicationELB, AWS/RDS',
      helpText:
        'Separated by commas. Leave empty for logs only. AWS charges for each metric read, so list only what you need.',
    },
    {
      key: 'metricLimit',
      label: 'Most metrics per namespace',
      defaultValue: String(DEFAULT_LIMIT),
      helpText:
        'Each combination of a metric and a resource counts as one. Any beyond this are not read.',
    },
    AWS_SOURCE_NAME_FIELD,
  ],
  build: (ctx) => {
    const { fieldValues } = ctx;
    const region = fieldValues.region.trim() || 'us-east-1';
    const namespaces = listValues(fieldValues.namespaces);
    const enteredGroups = listValues(fieldValues.logGroups);
    const logGroups =
      enteredGroups.length === 0 && namespaces.length === 0 ? ['/aws/lambda/*'] : enteredGroups;
    const limit = Math.max(1, Math.floor(Number(fieldValues.metricLimit)) || DEFAULT_LIMIT);

    const logs = cloudWatchLogReceivers(region, logGroups, '2m');
    const metrics = namespaces.map((namespace, index) => {
      const id = `aws_cloudwatch/metrics_${index + 1}`;
      return { id, yaml: metricsReceiver(id, region, namespace, limit) };
    });
    const hasLogs = logs.ids.length > 0;
    const hasMetrics = metrics.length > 0;

    return awsCollectorResult({
      id: 'aws-cloudwatch',
      title: 'AWS CloudWatch',
      ctx,
      receiversYaml: [logs.yaml, ...metrics.map((m) => m.yaml)].filter(Boolean).join('\n\n'),
      policy: [
        ...(hasLogs
          ? readLogGroupsStatements(region, logGroups, listValues(fieldValues.kmsKeys))
          : []),
        ...(hasMetrics ? [readMetricsStatement()] : []),
      ],
      processorsYaml: [hasLogs ? LOG_PROCESSORS_YAML : '', hasMetrics ? METRIC_PROCESSORS_YAML : '']
        .filter(Boolean)
        .join('\n'),
      logs: { receivers: logs.ids, processors: ['transform/log_group'] },
      metrics: {
        receivers: metrics.map((m) => m.id),
        processors: ['transform/cloudwatch_metrics'],
      },
      serviceName: false,
      notes: [
        hasLogs
          ? 'If the logs are JSON, turn on Settings → Log parsing → Parse JSON messages into fields.'
          : '',
        hasMetrics
          ? 'Metrics are 10 minutes behind, because AWS publishes them late, and are named like AWS_RDS_CPUUtilization.'
          : '',
      ]
        .filter(Boolean)
        .join(' '),
    });
  },
};
