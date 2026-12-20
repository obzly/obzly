import { listValues, yamlString } from './awsCommon';
import {
  BATCH_PROCESSOR_YAML,
  COLLECTOR_IMAGE,
  MEMORY_LIMITER_PROCESSOR_YAML,
  SOURCE_NAME_FIELD,
  extensionsYaml,
  otlpHttpExporterYaml,
  serviceExtensionsYaml,
  sourceNameAttributeYaml,
} from './otelCollectorCommon';
import type { DataSourceDefinition } from './types';

// Azure Monitor metrics of Azure OpenAI (and Foundry) resources. The receiver names them
// azure_<metric>_<aggregation> in lower case, with dimensions as metadata_<Dimension>.
const METRICS = `      "Microsoft.CognitiveServices/accounts":
        AzureOpenAIRequests: [Total]
        ProcessedPromptTokens: [Total]
        GeneratedTokens: [Total]
        AzureOpenAIContextTokensCached: [Total]
        AzureOpenAITimeToResponse: [Average, Maximum]
        AzureOpenAINormalizedTTFTInMS: [Average]
        AzureOpenAITokenPerSecond: [Average]
        AzureOpenAIProvisionedManagedUtilizationV2: [Average]`;

const AUTH: Record<string, { yaml: string; env: string[]; note: string }> = {
  service_principal: {
    yaml: `    credentials: service_principal
    tenant_id: "\${env:AZURE_TENANT_ID}"
    client_id: "\${env:AZURE_CLIENT_ID}"
    client_secret: "\${env:AZURE_CLIENT_SECRET}"`,
    env: ['AZURE_TENANT_ID', 'AZURE_CLIENT_ID', 'AZURE_CLIENT_SECRET'],
    note: 'Create a service principal with the Monitoring Reader role on the subscription (or the resource groups), and set its tenant, client id and secret in the environment.',
  },
  managed_identity: {
    yaml: `    credentials: managed_identity
    client_id: "\${env:AZURE_CLIENT_ID}"`,
    env: ['AZURE_CLIENT_ID'],
    note: 'Give the VM or container app a managed identity with the Monitoring Reader role, and set AZURE_CLIENT_ID for a user-assigned one.',
  },
};

export const azureOpenAiDataSource: DataSourceDefinition = {
  id: 'azure-openai',
  name: 'Azure OpenAI',
  category: 'AI Tools',
  description:
    'Requests, 429s, tokens, time to response and to first token per deployment, from Azure Monitor.',
  fields: [
    {
      key: 'subscriptions',
      label: 'Subscription IDs',
      defaultValue: '',
      placeholder: '00000000-0000-0000-0000-000000000000',
      required: true,
      helpText: 'Separated by commas.',
    },
    {
      key: 'resourceGroups',
      label: 'Resource groups (optional)',
      defaultValue: '',
      placeholder: 'rg-contoso-ai',
      helpText: 'Separated by commas. Empty: every Azure OpenAI resource in the subscriptions.',
    },
    {
      key: 'auth',
      label: 'Sign in with',
      defaultValue: 'service_principal',
      options: [
        { value: 'service_principal', label: 'Service principal (client secret)' },
        { value: 'managed_identity', label: 'Managed identity' },
      ],
    },
    SOURCE_NAME_FIELD,
  ],
  build: ({ baseUrl, apiKey, fieldValues }) => {
    const subscriptions = listValues(fieldValues.subscriptions);
    const groups = listValues(fieldValues.resourceGroups);
    const auth = AUTH[fieldValues.auth] ?? AUTH.service_principal;
    const list = (values: string[]) => `[${values.map(yamlString).join(', ')}]`;

    const collectorYaml = `# Obzly OpenTelemetry Collector config for Azure OpenAI.
# Run one copy only: a second one would send everything twice.

receivers:
  azure_monitor:
    subscription_ids: ${list(subscriptions.length ? subscriptions : ['00000000-0000-0000-0000-000000000000'])}${
      groups.length
        ? `
    resource_groups: ${list(groups)}`
        : ''
    }
    services: ["Microsoft.CognitiveServices/accounts"]
${auth.yaml}
    collection_interval: 60s
    use_batch_api: true
    dimensions:
      enabled: true
    metrics:
${METRICS}

processors:
${MEMORY_LIMITER_PROCESSOR_YAML}
${BATCH_PROCESSOR_YAML}
  resource:
    attributes:
      - key: cloud.provider
        value: azure
        action: upsert
      - key: service.name
        value: azure-openai
        action: upsert
      - key: obzly_data_source
        value: azure-openai
        action: upsert${sourceNameAttributeYaml(fieldValues)}

${extensionsYaml()}

exporters:
${otlpHttpExporterYaml(baseUrl)}

service:
${serviceExtensionsYaml()}
  pipelines:
    metrics:
      receivers: [azure_monitor]
      processors: [memory_limiter, resource, batch]
      exporters: [otlp_http]
`;

    const composeYaml = `services:
  obzly-azure-openai:
    image: ${COLLECTOR_IMAGE}
    container_name: obzly-azure-openai
    restart: unless-stopped
    command: ["--config=/etc/otel/config.yaml"]
    environment:
      OBZLY_API_KEY: "${apiKey}"
      # Taken from your shell or an .env file.
${auth.env.map((name) => `      ${name}:`).join('\n')}
    volumes:
      - ./otel-collector-config.yaml:/etc/otel/config.yaml:ro
`;

    return {
      filename: 'otel-collector-config.yaml',
      language: 'yaml',
      content: collectorYaml,
      files: [
        { filename: 'otel-collector-config.yaml', language: 'yaml', content: collectorYaml },
        { filename: 'docker-compose.yml', language: 'yaml', content: composeYaml },
      ],
      instructions: [
        `1. ${auth.note}`,
        '2. Save both files next to each other and run: docker compose up -d.',
        '3. Create a dashboard from the Azure OpenAI template. Azure publishes these metrics a few ' +
          'minutes late; 429s are AzureOpenAIRequests with StatusCode 429.',
      ].join('\n'),
    };
  },
};
