import type { Panel, Tab, Variable } from '../../../entity/dashboards';

// AI presets built on metrics, as stored (dots as "_", histograms as _sum/_count/_bucket).
// Several senders report the same thing under older and newer names, or as a counter in one
// version and a histogram in another, so queries `or` the forms together.

function panel(
  title: string,
  type: Panel['type'],
  promQuery: string,
  gridPos: Panel['gridPos'],
  unit?: Panel['unit'],
): Panel {
  return { id: crypto.randomUUID(), title, type, source: 'metrics', promQuery, unit, gridPos };
}

const tab = (title: string, panels: Panel[]): Tab => ({ id: crypto.randomUUID(), title, panels });

/** increase() of a counter, or of a histogram's _sum when the sender records one. */
const total = (metric: string, selector: string, window: string, by = '') => {
  const group = by ? ` by (${by})` : '';
  return (
    `(sum${group} (increase(${metric}_sum{${selector}}[${window}]))` +
    ` or sum${group} (increase(${metric}{${selector}}[${window}])))`
  );
};

// ---------------------------------------------------------------- LLM apps (gen_ai metrics)

export const llmAppsVariables: Variable[] = [
  { key: 'service', label: 'Service', source: 'metricLabel', metricLabelName: 'service_name' },
  { key: 'model', label: 'Model', source: 'metricLabel', metricLabelName: 'gen_ai_request_model' },
];

const LLM_SEL = 'service_name=~"${service}", gen_ai_request_model=~"${model}"';

// gen_ai.client.token.usage (histogram, gen_ai.token.type) is what most instrumentations and
// LiteLLM send today; gen_ai.client.inference.usage.*_tokens are the newer counters.
const llmTokens = (type: 'input' | 'output', window: string, by = '') =>
  `(${total('gen_ai_client_token_usage', `${LLM_SEL}, gen_ai_token_type="${type}"`, window, by)}` +
  ` or ${total(`gen_ai_client_inference_usage_${type}_tokens`, LLM_SEL, window, by)})`;

const llmDuration = (suffix: '_count' | '_sum' | '_bucket', selector = LLM_SEL) =>
  `gen_ai_client_operation_duration${suffix}{${selector}}`;

const llmCalls = (window: string, by = '', extra = '') => {
  const group = by ? ` by (${by})` : '';
  const selector = extra ? `${LLM_SEL}, ${extra}` : LLM_SEL;
  return (
    `(sum${group} (increase(gen_ai_client_operation_duration_count{${selector}}[${window}]))` +
    ` or sum${group} (increase(gen_ai_client_inference_duration_count{${selector}}[${window}])))`
  );
};

const llmQuantile = (q: number, window: string, by = '') =>
  `histogram_quantile(${q}, sum by (le${by ? `, ${by}` : ''}) (rate(${llmDuration('_bucket')}[${window}])))` +
  ` or histogram_quantile(${q}, sum by (le${by ? `, ${by}` : ''}) (rate(gen_ai_client_inference_duration_bucket{${LLM_SEL}}[${window}])))`;

export function llmAppsTabs(): Tab[] {
  return [
    tab('LLM apps', [
      panel('Calls, last 24 h', 'stat', llmCalls('1d'), { x: 0, y: 0, w: 2, h: 4 }),
      panel('Input tokens, last 24 h', 'stat', llmTokens('input', '1d'), {
        x: 2,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel('Output tokens, last 24 h', 'stat', llmTokens('output', '1d'), {
        x: 4,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel(
        'Errors, last 24 h',
        'stat',
        `${llmCalls('1d', '', 'error_type!=""')} / ${llmCalls('1d')}`,
        { x: 6, y: 0, w: 2, h: 4 },
        'percent',
      ),
      panel('p95 latency (s)', 'stat', llmQuantile(0.95, '1h'), { x: 8, y: 0, w: 2, h: 4 }),
      panel(
        'LiteLLM cost, last 24 h (USD)',
        'stat',
        `${total('gen_ai_usage_cost', 'service_name=~"${service}"', '1d')} or vector(0)`,
        { x: 10, y: 0, w: 2, h: 4 },
      ),
      panel('Calls by model', 'line', llmCalls('5m', 'gen_ai_request_model'), {
        x: 0,
        y: 4,
        w: 6,
        h: 8,
      }),
      panel('p95 latency by model (s)', 'line', llmQuantile(0.95, '5m', 'gen_ai_request_model'), {
        x: 6,
        y: 4,
        w: 6,
        h: 8,
      }),
      panel(
        'Tokens per hour, input and output',
        'bar',
        `label_replace(${llmTokens('input', '1h')}, "type", "input", "", "")` +
          ` or label_replace(${llmTokens('output', '1h')}, "type", "output", "", "")`,
        { x: 0, y: 12, w: 6, h: 8 },
      ),
      panel('Errors by type', 'bar', llmCalls('1h', 'error_type', 'error_type!=""'), {
        x: 6,
        y: 12,
        w: 6,
        h: 8,
      }),
      panel(
        'Time to first token p95 (s)',
        'line',
        `histogram_quantile(0.95, sum by (le, gen_ai_request_model) (rate(gen_ai_server_time_to_first_token_bucket{${LLM_SEL}}[5m])))` +
          ` or histogram_quantile(0.95, sum by (le, gen_ai_request_model) (rate(gen_ai_client_inference_time_to_first_chunk_bucket{${LLM_SEL}}[5m])))`,
        { x: 0, y: 20, w: 6, h: 8 },
      ),
      panel(
        'Top services by tokens (7 days)',
        'table',
        `topk(10, ${llmTokens('input', '7d', 'service_name')} + ${llmTokens('output', '7d', 'service_name')})`,
        { x: 6, y: 20, w: 6, h: 8 },
      ),
    ]),
  ];
}

// ---------------------------------------------------------------- Codex CLI and Gemini CLI

export const codingAgentsVariables: Variable[] = [
  { key: 'user', label: 'User', source: 'metricLabel', metricLabelName: 'user_email' },
  { key: 'model', label: 'Model', source: 'metricLabel', metricLabelName: 'model' },
];

const CA_SEL = 'user_email=~"${user}", model=~"${model}"';

// Codex sends some instruments twice (".v2" names); only the first ones are read.
const codexTokens = (window: string, by = '') =>
  total('codex_turn_token_usage', CA_SEL, window, by);
const geminiTokens = (window: string, by = '', type = '') =>
  total('gemini_cli_token_usage', type ? `${CA_SEL}, type=~"${type}"` : CA_SEL, window, by);

export function codingAgentsTabs(): Tab[] {
  return [
    tab('Codex & Gemini CLI', [
      panel(
        'Codex cost, last 7 days (USD)',
        'stat',
        `${total('codex_turn_cost_microusd', CA_SEL, '7d')} / 1e6 or vector(0)`,
        { x: 0, y: 0, w: 3, h: 4 },
      ),
      panel('Codex tokens, last 7 days', 'stat', `${codexTokens('7d')} or vector(0)`, {
        x: 3,
        y: 0,
        w: 3,
        h: 4,
      }),
      panel(
        'Gemini CLI tokens, last 7 days',
        'stat',
        `${geminiTokens('7d', '', 'input|output|thought')} or vector(0)`,
        { x: 6, y: 0, w: 3, h: 4 },
      ),
      panel(
        'Gemini CLI sessions, last 7 days',
        'stat',
        `sum(increase(gemini_cli_session_count{user_email=~"\${user}"}[7d])) or vector(0)`,
        { x: 9, y: 0, w: 3, h: 4 },
      ),
      panel(
        'Codex tokens per day, by type',
        'bar',
        total('codex_turn_token_usage', CA_SEL, '1d', 'token_type'),
        { x: 0, y: 4, w: 6, h: 8 },
      ),
      panel('Gemini CLI tokens per day, by type', 'bar', geminiTokens('1d', 'type'), {
        x: 6,
        y: 4,
        w: 6,
        h: 8,
      }),
      panel(
        'Gemini CLI requests by status code',
        'bar',
        `sum by (status_code) (increase(gemini_cli_api_request_count{${CA_SEL}}[1h]))`,
        { x: 0, y: 12, w: 6, h: 8 },
      ),
      panel(
        'Gemini CLI lines changed per day',
        'bar',
        `sum by (type) (increase(gemini_cli_lines_changed{user_email=~"\${user}"}[1d]))`,
        { x: 6, y: 12, w: 6, h: 8 },
      ),
      panel(
        'Top users by Codex cost (30 days, USD)',
        'table',
        `topk(10, ${total('codex_turn_cost_microusd', CA_SEL, '30d', 'user_email')} / 1e6)`,
        { x: 0, y: 20, w: 6, h: 8 },
      ),
      panel(
        'Top users by Gemini CLI tokens (30 days)',
        'table',
        `topk(10, ${geminiTokens('30d', 'user_email', 'input|output|thought')})`,
        { x: 6, y: 20, w: 6, h: 8 },
      ),
    ]),
  ];
}

// ---------------------------------------------------------------- Amazon Bedrock (CloudWatch)

export const bedrockVariables: Variable[] = [
  { key: 'model', label: 'Model', source: 'metricLabel', metricLabelName: 'ModelId' },
];

// From the AWS CloudWatch source with the AWS/Bedrock namespace: one point per 5-minute
// period and statistic (stat label), named AWS_Bedrock_<MetricName>.
const BR_SEL = 'ModelId=~"${model}"';
const bedrockSum = (metric: string, window: string, by = '') =>
  `sum${by ? ` by (${by})` : ''} (sum_over_time(AWS_Bedrock_${metric}{${BR_SEL}, stat="Sum"}[${window}]))`;
const bedrockAvg = (metric: string, window: string, by = '') =>
  `avg${by ? ` by (${by})` : ''} (avg_over_time(AWS_Bedrock_${metric}{${BR_SEL}, stat="Average"}[${window}]))`;

export function bedrockTabs(): Tab[] {
  return [
    tab('Amazon Bedrock', [
      panel('Invocations, last 24 h', 'stat', bedrockSum('Invocations', '1d'), {
        x: 0,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel('Input tokens, last 24 h', 'stat', bedrockSum('InputTokenCount', '1d'), {
        x: 2,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel('Output tokens, last 24 h', 'stat', bedrockSum('OutputTokenCount', '1d'), {
        x: 4,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel(
        'Throttled, last 24 h',
        'stat',
        `${bedrockSum('InvocationThrottles', '1d')} or vector(0)`,
        { x: 6, y: 0, w: 2, h: 4 },
      ),
      panel(
        'Errors, last 24 h',
        'stat',
        `(${bedrockSum('InvocationClientErrors', '1d')} or vector(0)) + (${bedrockSum('InvocationServerErrors', '1d')} or vector(0))`,
        { x: 8, y: 0, w: 2, h: 4 },
      ),
      panel('Avg latency (ms)', 'stat', bedrockAvg('InvocationLatency', '1h'), {
        x: 10,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel('Invocations by model', 'bar', bedrockSum('Invocations', '1h', 'ModelId'), {
        x: 0,
        y: 4,
        w: 6,
        h: 8,
      }),
      panel(
        'Latency by model (ms, average)',
        'line',
        bedrockAvg('InvocationLatency', '15m', 'ModelId'),
        {
          x: 6,
          y: 4,
          w: 6,
          h: 8,
        },
      ),
      panel(
        'Tokens per hour, input and output',
        'bar',
        `label_replace(${bedrockSum('InputTokenCount', '1h')}, "type", "input", "", "")` +
          ` or label_replace(${bedrockSum('OutputTokenCount', '1h')}, "type", "output", "", "")`,
        { x: 0, y: 12, w: 6, h: 8 },
      ),
      panel(
        'Throttles and errors per hour',
        'bar',
        `label_replace(${bedrockSum('InvocationThrottles', '1h')}, "kind", "throttled", "", "")` +
          ` or label_replace(${bedrockSum('InvocationClientErrors', '1h')}, "kind", "client errors", "", "")` +
          ` or label_replace(${bedrockSum('InvocationServerErrors', '1h')}, "kind", "server errors", "", "")`,
        { x: 6, y: 12, w: 6, h: 8 },
      ),
      panel(
        'Time to first token by model (ms, average)',
        'line',
        bedrockAvg('TimeToFirstToken', '15m', 'ModelId'),
        { x: 0, y: 20, w: 6, h: 8 },
      ),
      panel(
        'Cache reads and writes per hour (tokens)',
        'bar',
        `label_replace(${bedrockSum('CacheReadInputTokenCount', '1h')}, "type", "cache read", "", "")` +
          ` or label_replace(${bedrockSum('CacheWriteInputTokenCount', '1h')}, "type", "cache write", "", "")`,
        { x: 6, y: 20, w: 6, h: 8 },
      ),
    ]),
  ];
}

// ---------------------------------------------------------------- Azure OpenAI (Azure Monitor)

export const azureOpenAiVariables: Variable[] = [
  {
    key: 'deployment',
    label: 'Deployment',
    source: 'metricLabel',
    metricLabelName: 'metadata_ModelDeploymentName',
  },
];

// From the collector's azuremonitor receiver: azure_<metric>_<aggregation>, one point per
// collection with the dimensions as metadata_<Dimension> labels.
const AZ_SEL = 'metadata_ModelDeploymentName=~"${deployment}"';
const azureTotal = (metric: string, window: string, by = '', extra = '') =>
  `sum${by ? ` by (${by})` : ''} (sum_over_time(azure_${metric}_total{${extra ? `${AZ_SEL}, ${extra}` : AZ_SEL}}[${window}]))`;
const azureAvg = (metric: string, window: string, by = '') =>
  `avg${by ? ` by (${by})` : ''} (avg_over_time(azure_${metric}_average{${AZ_SEL}}[${window}]))`;

export function azureOpenAiTabs(): Tab[] {
  return [
    tab('Azure OpenAI', [
      panel('Requests, last 24 h', 'stat', azureTotal('azureopenairequests', '1d'), {
        x: 0,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel(
        'Throttled (429), last 24 h',
        'stat',
        `${azureTotal('azureopenairequests', '1d', '', 'metadata_StatusCode="429"')} or vector(0)`,
        { x: 2, y: 0, w: 2, h: 4 },
      ),
      panel('Prompt tokens, last 24 h', 'stat', azureTotal('processedprompttokens', '1d'), {
        x: 4,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel('Generated tokens, last 24 h', 'stat', azureTotal('generatedtokens', '1d'), {
        x: 6,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel('Time to response (ms)', 'stat', azureAvg('azureopenaitimetoresponse', '1h'), {
        x: 8,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel('Time to first token (ms)', 'stat', azureAvg('azureopenainormalizedttftinms', '1h'), {
        x: 10,
        y: 0,
        w: 2,
        h: 4,
      }),
      panel(
        'Requests by status code',
        'bar',
        azureTotal('azureopenairequests', '1h', 'metadata_StatusCode'),
        { x: 0, y: 4, w: 6, h: 8 },
      ),
      panel(
        'Requests by deployment',
        'bar',
        azureTotal('azureopenairequests', '1h', 'metadata_ModelDeploymentName'),
        { x: 6, y: 4, w: 6, h: 8 },
      ),
      panel(
        'Tokens per hour, prompt and generated',
        'bar',
        `label_replace(${azureTotal('processedprompttokens', '1h')}, "type", "prompt", "", "")` +
          ` or label_replace(${azureTotal('generatedtokens', '1h')}, "type", "generated", "", "")`,
        { x: 0, y: 12, w: 6, h: 8 },
      ),
      panel(
        'Time to response by deployment (ms)',
        'line',
        azureAvg('azureopenaitimetoresponse', '15m', 'metadata_ModelDeploymentName'),
        { x: 6, y: 12, w: 6, h: 8 },
      ),
    ]),
  ];
}
