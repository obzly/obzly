// What a pattern's template says about a sampling rule on it.

// "level": "info" or "level": <str>, as patterns print them.
const LEVEL_FIELD =
  /"(?:level|severity|lvl|loglevel|log_level|levelname)": ?(?:"[^"]*"|\d+|<\w+>)/gi;
const KEY = /"[^"\n]*": ?/g;
const PLACEHOLDER = /<\w+>/g;

/**
 * Whether the template of a JSON log has no text of its own, only keys and a
 * level: such a pattern takes in every message of the service with these keys.
 */
export const isWidePattern = (template: string): boolean => {
  const text = template.trim();
  if (!text.startsWith('{')) return false;
  // Saved rules cut long templates: what is after the last whole line is dropped.
  const whole = text.endsWith('}') ? text : text.slice(0, text.lastIndexOf('\n') + 1);
  if (!whole) return false;
  const fixed = whole.replace(LEVEL_FIELD, ' ').replace(KEY, ' ').replace(PLACEHOLDER, ' ');
  return !/[\p{L}\p{N}]/u.test(fixed);
};

/** A request to a health check URL, or from a health checker. */
export const isHealthCheck = (template: string): boolean => template.includes('<health>');

/** Whether a request's template says it was answered with an error. */
export const isFailedRequest = (template: string): boolean => /\b[45]xx\b/.test(template);
