/** Past this a message shows as stored: indenting and highlighting it would stall the page. */
export const MAX_FORMATTED_MESSAGE_CHARS = 256 * 1024;

export interface FormattedLogMessage {
  /** What to show (and copy): the indented JSON, or the message as stored. */
  text: string;
  isJson: boolean;
}

const isBlank = (c: string) => c === ' ' || c === '\n' || c === '\r' || c === '\t';

/**
 * Re-indents valid JSON two spaces per level, changing only whitespace
 * outside strings: keys stay in their order, numbers and escapes as sent
 * (JSON.parse would round a 64-bit id and drop "10.50"'s zero).
 */
const indentJson = (json: string): string => {
  const parts: string[] = [];
  const newline = (depth: number) => `\n${'  '.repeat(depth)}`;
  let depth = 0;
  let inString = false;
  let escaped = false;
  let stringStart = 0;
  for (let i = 0; i < json.length; i++) {
    const c = json[i];
    if (inString) {
      if (escaped) escaped = false;
      else if (c === '\\') escaped = true;
      else if (c === '"') {
        inString = false;
        parts.push(json.slice(stringStart, i + 1));
      }
      continue;
    }
    if (isBlank(c)) continue;
    switch (c) {
      case '"':
        inString = true;
        stringStart = i;
        break;
      case '{':
      case '[': {
        let next = i + 1;
        while (next < json.length && isBlank(json[next])) next++;
        if (json[next] === (c === '{' ? '}' : ']')) {
          parts.push(c, json[next]);
          i = next;
        } else {
          depth++;
          parts.push(c, newline(depth));
        }
        break;
      }
      case '}':
      case ']':
        depth--;
        parts.push(newline(depth), c);
        break;
      case ',':
        parts.push(',', newline(depth));
        break;
      case ':':
        parts.push(': ');
        break;
      default:
        parts.push(c);
    }
  }
  return parts.join('');
};

/**
 * A log message to show in full: a JSON object or array indented two spaces
 * (ingest may store it as sent, on one line), anything else as stored.
 */
export const formatLogMessage = (message: string): FormattedLogMessage => {
  const raw = { text: message, isJson: false };
  const trimmed = message.trim();
  if (trimmed.length < 2 || trimmed.length > MAX_FORMATTED_MESSAGE_CHARS) return raw;
  const first = trimmed[0];
  const last = trimmed[trimmed.length - 1];
  if (!((first === '{' && last === '}') || (first === '[' && last === ']'))) return raw;
  try {
    JSON.parse(trimmed);
  } catch {
    return raw;
  }
  return { text: indentJson(trimmed), isJson: true };
};
