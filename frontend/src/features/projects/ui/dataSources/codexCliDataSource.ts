import type { DataSourceDefinition } from './types';

// Codex CLI exports OTLP itself, configured in ~/.codex/config.toml.
export const codexCliDataSource: DataSourceDefinition = {
  id: 'codex-cli',
  name: 'Codex CLI',
  relayable: true,
  category: 'AI Tools',
  description:
    "OpenAI Codex CLI's telemetry: requests, tokens, cost estimate, tools and errors per user and model.",
  fields: [
    {
      key: 'logPrompts',
      label: 'Include prompt text',
      defaultValue: 'no',
      type: 'checkbox',
      helpText:
        'Off by default. Even when on, Obzly keeps prompts only if the project keeps prompts and responses (AI Observability, Settings).',
    },
  ],
  build: ({ baseUrl, apiKey, fieldValues }) => {
    const exporter = (path: string) =>
      `{ otlp-http = { endpoint = "${baseUrl}${path}", protocol = "binary", headers = { "X-API-Key" = "${apiKey}" } } }`;
    const content = `# Merge into ~/.codex/config.toml (or the managed config you roll out).
[otel]
environment = "prod"
log_user_prompt = ${fieldValues.logPrompts === 'yes'}
exporter = ${exporter('/v1/logs')}
trace_exporter = ${exporter('/v1/traces')}
metrics_exporter = ${exporter('/v1/metrics')}
`;
    return {
      filename: 'config.toml',
      language: 'toml',
      content,
      instructions:
        'Merge the [otel] table into ~/.codex/config.toml and start a new codex session. Usage ' +
        'shows up under AI Observability, Codex & Gemini; the Codex & Gemini CLI dashboard ' +
        "template reads Codex's metrics. Cost is Codex's own estimate.",
    };
  },
};
