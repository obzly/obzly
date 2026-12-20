import type { DataSourceDefinition } from './types';

// Gemini CLI exports OTLP itself. Its logPrompts setting is on unless turned off.
export const geminiCliDataSource: DataSourceDefinition = {
  id: 'gemini-cli',
  name: 'Gemini CLI',
  relayable: true,
  category: 'AI Tools',
  description:
    "Google Gemini CLI's telemetry: requests, tokens, tools, errors and lines changed per user and model.",
  fields: [
    {
      key: 'logPrompts',
      label: 'Include prompt text',
      defaultValue: 'no',
      type: 'checkbox',
      helpText:
        'Gemini CLI sends prompts unless told not to. Even when on, Obzly keeps them only if the project keeps prompts and responses.',
    },
  ],
  build: ({ baseUrl, apiKey, fieldValues }) => {
    const settings = {
      telemetry: {
        enabled: true,
        target: 'local',
        otlpEndpoint: baseUrl,
        otlpProtocol: 'http',
        logPrompts: fieldValues.logPrompts === 'yes',
      },
    };
    const env = `# The API key goes in a header, which settings.json can't set.
export OTEL_EXPORTER_OTLP_HEADERS="X-API-Key=${apiKey}"
`;
    return {
      filename: 'settings.json',
      language: 'json',
      content: '',
      files: [
        {
          filename: '.gemini/settings.json (merge)',
          language: 'json',
          content: JSON.stringify(settings, null, 2) + '\n',
        },
        { filename: 'obzly-gemini-cli.env', language: 'bash', content: env },
      ],
      instructions:
        'Merge the telemetry block into ~/.gemini/settings.json (or the system settings file you ' +
        'roll out), add the env line to your shell profile, and start a new gemini session. ' +
        'Usage shows up under AI Observability, Codex & Gemini. Costs come from the model ' +
        'prices in AI Observability, Settings.',
    };
  },
};
