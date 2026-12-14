import {
  AWS_SERVICE_NAME_FIELD,
  type AwsLogFormat,
  LINES_FORMAT,
  SUBSCRIPTION_FORMAT,
  awsCollectorConfig,
  awsServiceName,
  numberedSteps,
  yamlString,
} from './awsCommon';
import { COLLECTOR_IMAGE } from './otelCollectorCommon';
import type { DataSourceDefinition } from './types';

const CADDY_IMAGE = 'caddy:2.11.9';
const PORT = 4433;
const HOST_PATTERN = /^(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z][a-z0-9-]*[a-z0-9]$/i;

const FORMATS: Record<string, AwsLogFormat> = {
  lines: LINES_FORMAT,
  cloudwatch: SUBSCRIPTION_FORMAT,
};

// The API key doubles as Firehose's access key: one secret, which can only send data.
function receiverYaml(format: AwsLogFormat): string {
  return `  awsfirehose:
    endpoint: 0.0.0.0:${PORT}
    access_key: "\${env:OBZLY_API_KEY}"
    encoding: ${format.extension}
    # Firehose drops a request that is refused for its size, and they can be large.
    max_request_body_size: 104857600`;
}

function composeYaml(apiKey: string, host: string, ownProxy: boolean): string {
  const ports = ownProxy
    ? `
    ports:
      - "${PORT}:${PORT}"
      # For the load balancer's health check.
      - "13133:13133"`
    : '';
  const caddy = ownProxy
    ? ''
    : `

  # Gets the certificate Firehose asks for, and renews it.
  caddy:
    image: ${CADDY_IMAGE}
    container_name: obzly-aws-firehose-caddy
    restart: unless-stopped
    command: [caddy, reverse-proxy, --from, ${yamlString(host)}, --to, "obzly-aws-firehose:${PORT}"]
    ports:
      - "80:80"
      - "443:443"
    volumes:
      - obzly-aws-firehose-caddy:/data

volumes:
  obzly-aws-firehose-caddy:`;
  return `services:
  obzly-aws-firehose:
    image: ${COLLECTOR_IMAGE}
    container_name: obzly-aws-firehose
    restart: unless-stopped
    command: ["--config=/etc/otel/config.yaml"]
    environment:
      OBZLY_API_KEY: "${apiKey}"
    volumes:
      - ./otel-collector-config.yaml:/etc/otel/config.yaml:ro${ports}${caddy}
`;
}

export const awsFirehoseDataSource: DataSourceDefinition = {
  id: 'aws-firehose',
  name: 'Amazon Data Firehose',
  category: 'Cloud',
  description:
    'Logs from a Firehose stream (Kinesis), sent straight on without storing them in S3.',
  fields: [
    {
      key: 'host',
      label: 'Public host name of the collector',
      defaultValue: '',
      required: true,
      placeholder: 'firehose.example.com',
      validate: (value) =>
        HOST_PATTERN.test(value)
          ? undefined
          : 'Use only the host name, like firehose.example.com, without https:// or a path',
      helpText:
        'Firehose only sends to a public HTTPS address on port 443. If you can’t have one, let ' +
        'Firehose write to S3 and use the AWS S3 files source.',
    },
    {
      key: 'https',
      label: 'HTTPS',
      defaultValue: 'caddy',
      options: [
        { value: 'caddy', label: 'Included (Caddy with a Let’s Encrypt certificate)' },
        { value: 'own', label: 'My own load balancer or proxy' },
      ],
    },
    {
      key: 'format',
      label: 'What the stream carries',
      defaultValue: 'lines',
      options: [
        { value: 'lines', label: 'Logs, one per line or record (text or JSON)' },
        { value: 'cloudwatch', label: 'CloudWatch Logs (subscription filter)' },
      ],
    },
    AWS_SERVICE_NAME_FIELD,
  ],
  build: (ctx) => {
    const { fieldValues } = ctx;
    const host = fieldValues.host.trim() || 'firehose.example.com';
    const ownProxy = fieldValues.https === 'own';
    const format = FORMATS[fieldValues.format] ?? LINES_FORMAT;
    const { yaml } = awsCollectorConfig({
      id: 'aws-firehose',
      title: 'Amazon Data Firehose',
      ctx,
      receiversYaml: receiverYaml(format),
      push: { format },
      processorsYaml: format.processorYaml,
      logs: { receivers: ['awsfirehose'], processors: [format.processor] },
      serviceName: awsServiceName(fieldValues, format),
    });
    const files = [
      { filename: 'otel-collector-config.yaml', language: 'yaml', content: yaml },
      {
        filename: 'docker-compose.yml',
        language: 'yaml',
        content: composeYaml(ctx.apiKey, host, ownProxy),
      },
    ];
    return {
      ...files[0],
      files,
      instructions: numberedSteps([
        ownProxy
          ? `Point ${host} at your load balancer, with a certificate from a public authority (ACM ` +
            `works) on port 443. Forward to port ${PORT} of the collector, and check its health at ` +
            'port 13133, path /. Keep both ports closed to everyone else.'
          : `Point ${host} at the machine that will run this, and open ports 80 and 443 on it. ` +
            'Port 80 is only for getting the certificate.',
        'Save both files next to each other and run: docker compose up -d',
        'In Amazon Data Firehose, create a stream with the destination HTTP endpoint. Use the URL ' +
          `https://${host} and, as access key, the OBZLY_API_KEY value in docker-compose.yml.`,
        'Firehose asks for a backup bucket. Keep "Failed data only": what can’t be delivered within ' +
          'the retry duration ends up there.',
        format === SUBSCRIPTION_FORMAT
          ? 'Add a subscription filter to each CloudWatch log group, with this stream as its ' +
            'destination. Leave "Decompress source records" off in Firehose.'
          : 'If the logs are JSON, turn on Settings → Log parsing → Parse JSON messages into fields.',
      ]),
    };
  },
};
