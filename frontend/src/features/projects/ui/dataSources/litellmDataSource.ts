import type { DataSourceDefinition } from './types';

// The LiteLLM proxy exports OTLP itself. Its "otel" callback sends message content unless
// turn_off_message_logging is set; Obzly removes it at ingest anyway unless the project
// keeps prompts and responses.
export const litellmDataSource: DataSourceDefinition = {
  id: 'litellm',
  name: 'LiteLLM proxy',
  relayable: true,
  category: 'AI Tools',
  description:
    'Every call through a LiteLLM proxy: model, team, key, tokens, cost and latency, as LLM apps spans and gen_ai metrics.',
  fields: [
    {
      key: 'serviceName',
      label: 'Service name',
      defaultValue: 'litellm',
      helpText: 'How the proxy shows up in LLM apps and in traces.',
    },
  ],
  build: ({ baseUrl, apiKey, fieldValues }) => {
    const serviceName = fieldValues.serviceName?.trim() || 'litellm';
    const env = `OTEL_EXPORTER="otlp_http"
OTEL_ENDPOINT="${baseUrl}/v1/traces"
OTEL_HEADERS="X-API-Key=${apiKey}"
OTEL_SERVICE_NAME="${serviceName}"
OTEL_EXPORTER_OTLP_ENDPOINT="${baseUrl}"
OTEL_EXPORTER_OTLP_HEADERS="X-API-Key=${apiKey}"
OTEL_EXPORTER_OTLP_PROTOCOL="http/protobuf"
# gen_ai.client.token.usage, operation duration and cost metrics.
LITELLM_OTEL_INTEGRATION_ENABLE_METRICS="true"
`;
    const config = `litellm_settings:
  callbacks: ["otel"]
  # Keeps prompts and responses out of the spans. Obzly removes them at ingest
  # anyway unless the project keeps them (AI Observability, Settings).
  turn_off_message_logging: true
`;
    return {
      filename: 'obzly-litellm.env',
      language: 'bash',
      content: env,
      files: [
        { filename: 'obzly-litellm.env', language: 'bash', content: env },
        { filename: 'litellm-config.yaml (merge)', language: 'yaml', content: config },
      ],
      instructions:
        "Add these variables to the proxy's environment (or env_file in Compose), merge the " +
        'settings into its config.yaml and restart it. Calls show up under AI Observability, ' +
        'LLM apps, with team and key as span attributes; the LLM apps (gen_ai metrics) dashboard ' +
        "template adds LiteLLM's own cost figure.",
    };
  },
};
