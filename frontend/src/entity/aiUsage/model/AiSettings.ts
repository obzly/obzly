export interface AiSettings {
  projectId: string;
  /** Off by default: prompts and responses are removed at ingest. */
  captureContent: boolean;
  contentSamplePercent: number;
  contentRetentionDays: number;
  redactContent: boolean;
  /** Span attribute naming the customer of a call (stored name, dots as "_"). */
  customerAttribute: string;
  featureAttribute: string;
  updatedBy: string | null;
  updatedAt: string;
}

export type AiSettingsRequest = Pick<
  AiSettings,
  | 'captureContent'
  | 'contentSamplePercent'
  | 'contentRetentionDays'
  | 'redactContent'
  | 'customerAttribute'
  | 'featureAttribute'
>;

export type AiContentField =
  | 'content_system'
  | 'content_input'
  | 'content_output'
  | 'content_tool_arguments'
  | 'content_tool_result'
  | 'content_tools';

export interface AiContentItem {
  timestamp: number;
  traceId: string;
  spanId: string;
  source: 'span' | 'event';
  eventName: string;
  service: string;
  operation: string;
  model: string;
  agent: string;
  redacted: boolean;
  fields: Partial<Record<AiContentField, string>>;
}

export interface AiContentResponse {
  items: AiContentItem[];
}
