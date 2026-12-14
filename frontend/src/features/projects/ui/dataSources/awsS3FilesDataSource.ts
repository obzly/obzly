import {
  AWS_REGION_FIELD,
  AWS_SERVICE_NAME_FIELD,
  type AwsLogFormat,
  BUCKET_FIELD,
  LINES_FORMAT,
  PREFIX_FIELD,
  QUEUE_URL_FIELD,
  type S3FileFormat,
  SUBSCRIPTION_FORMAT,
  awsCollectorResult,
  awsServiceName,
  jsonFormat,
  s3Location,
  s3Receiver,
} from './awsCommon';
import type { DataSourceDefinition } from './types';

const FORMATS: Record<string, AwsLogFormat> = {
  lines: LINES_FORMAT,
  json: jsonFormat(false),
  'json-array': jsonFormat(true),
  cloudwatch: SUBSCRIPTION_FORMAT,
};

export const awsS3FilesDataSource: DataSourceDefinition = {
  id: 'aws-s3',
  name: 'AWS S3 files',
  category: 'Cloud',
  description: 'Logs that any app or AWS service writes to a bucket, as text or JSON.',
  fields: [
    { ...AWS_REGION_FIELD, helpText: 'The region of the bucket.' },
    BUCKET_FIELD,
    { ...PREFIX_FIELD, placeholder: 'orders/' },
    QUEUE_URL_FIELD,
    {
      key: 'format',
      label: 'What’s in the files',
      defaultValue: 'lines',
      options: [
        { value: 'lines', label: 'One log per line (text or JSON)' },
        { value: 'json', label: 'JSON objects, not one per line' },
        { value: 'json-array', label: 'A JSON array of logs' },
        { value: 'cloudwatch', label: 'CloudWatch Logs, sent there by Firehose' },
      ],
      helpText:
        'Files ending in .gz or .zst are decompressed. Parquet, ORC and Avro files can’t be read.',
    },
    AWS_SERVICE_NAME_FIELD,
  ],
  build: (ctx) => {
    const { fieldValues } = ctx;
    const region = fieldValues.region.trim() || 'us-east-1';
    const location = s3Location(region, fieldValues);
    const format = FORMATS[fieldValues.format] ?? LINES_FORMAT;
    const fromCloudWatch = format === SUBSCRIPTION_FORMAT;
    const files: S3FileFormat = {
      suffix: '',
      extension: format.extension,
      extensionYaml: format.extensionYaml,
      // CloudWatch Logs compresses what it sends, and Firehose names the files without .gz.
      gzip: fromCloudWatch,
    };
    return awsCollectorResult({
      id: 'aws-s3',
      title: 'AWS S3 files',
      ctx,
      receiversYaml: s3Receiver(region, location, files),
      s3: { region, location, format: files },
      processorsYaml: format.processorYaml,
      logs: { receivers: ['aws_s3'], processors: [format.processor] },
      serviceName: awsServiceName(fieldValues, format),
      notes: [
        'Every new file in that folder is read, so keep other files out of it, or set a suffix in ' +
          'the event notification. Give the queue a dead-letter queue as well: a file that can’t be ' +
          'read is tried again until it goes there.',
        fromCloudWatch
          ? 'In Firehose, leave decompression and compression off.'
          : 'If the logs are JSON, turn on Settings → Log parsing → Parse JSON messages into fields.',
      ].join(' '),
    });
  },
};
