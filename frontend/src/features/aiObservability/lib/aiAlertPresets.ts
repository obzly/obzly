import type { RuleRequest } from '../../../entity/alerting';

export interface AiAlertPreset {
  key: string;
  label: string;
  /** Which metrics the rule needs, shown next to the label. */
  needs: string;
  draft: Partial<RuleRequest>;
}

// Rules on metrics (alert rules can't filter spans by gen_ai attributes). Each sender's
// older and newer metric names are `or`ed, as in the AI dashboard templates.
const calls = (window: string, filter = '') =>
  `(sum by (service_name) (increase(gen_ai_client_operation_duration_count{${filter}}[${window}]))` +
  ` or sum by (service_name) (increase(gen_ai_client_inference_duration_count{${filter}}[${window}])))`;

const tokens = (window: string, offset = '') => {
  const at = offset ? ` offset ${offset}` : '';
  return (
    `(sum by (service_name) (increase(gen_ai_client_token_usage_sum[${window}]${at}))` +
    ` or sum by (service_name) (increase(gen_ai_client_inference_usage_input_tokens[${window}]${at})))`
  );
};

export const AI_ALERT_PRESETS: AiAlertPreset[] = [
  {
    key: 'llm-error-rate',
    label: 'LLM error rate over 5%',
    needs: 'gen_ai metrics',
    draft: {
      name: 'LLM error rate high',
      source: 'metrics',
      query: { promql: `${calls('10m', 'error_type!=""')} / ${calls('10m')}` },
      comparison: '>',
      threshold: 0.05,
      windowSeconds: 600,
      forSeconds: 300,
      summary: "More than 5% of an LLM service's calls failed in 10 minutes",
    },
  },
  {
    key: 'llm-p95',
    label: 'LLM p95 latency over 20 s',
    needs: 'gen_ai metrics',
    draft: {
      name: 'LLM p95 latency high',
      source: 'metrics',
      query: {
        promql:
          'histogram_quantile(0.95, sum by (le, service_name) (rate(gen_ai_client_operation_duration_bucket[10m])))' +
          ' or histogram_quantile(0.95, sum by (le, service_name) (rate(gen_ai_client_inference_duration_bucket[10m])))',
      },
      comparison: '>',
      threshold: 20,
      windowSeconds: 600,
      forSeconds: 600,
      summary: "An LLM service's calls take over 20 s at p95",
    },
  },
  {
    key: 'llm-token-spike',
    label: 'Tokens 3x the same hour yesterday',
    needs: 'gen_ai metrics',
    draft: {
      name: 'LLM token spike',
      source: 'metrics',
      query: { promql: `${tokens('1h')} / ${tokens('1h', '1d')}` },
      comparison: '>',
      threshold: 3,
      windowSeconds: 3600,
      forSeconds: 900,
      summary: 'An LLM service used over 3x the tokens of the same hour yesterday',
    },
  },
  {
    key: 'bedrock-throttles',
    label: 'Bedrock throttling',
    needs: 'Amazon Bedrock source',
    draft: {
      name: 'Bedrock requests throttled',
      source: 'metrics',
      query: {
        promql:
          'sum by (ModelId) (sum_over_time(AWS_Bedrock_InvocationThrottles{stat="Sum"}[15m]))',
      },
      comparison: '>',
      threshold: 0,
      windowSeconds: 900,
      summary: 'Amazon Bedrock throttled calls to a model',
    },
  },
  {
    key: 'azure-openai-429',
    label: 'Azure OpenAI 429s',
    needs: 'Azure OpenAI source',
    draft: {
      name: 'Azure OpenAI requests throttled',
      source: 'metrics',
      query: {
        promql:
          'sum by (metadata_ModelDeploymentName) (sum_over_time(azure_azureopenairequests_total{metadata_StatusCode="429"}[15m]))',
      },
      comparison: '>',
      threshold: 0,
      windowSeconds: 900,
      summary: 'Azure OpenAI returned 429 (too many requests) for a deployment',
    },
  },
];
