import { describe, expect, it } from 'vitest';

import { MAX_FORMATTED_MESSAGE_CHARS, formatLogMessage } from './formatLogMessage';

describe('formatLogMessage', () => {
  it('indents a compact JSON object two spaces, keys in the order sent', () => {
    const formatted = formatLogMessage(
      '{"msg":"signed in","user":{"id":7,"roles":["admin","dev"]}}',
    );

    expect(formatted.isJson).toBe(true);
    expect(formatted.text).toBe(
      '{\n  "msg": "signed in",\n  "user": {\n    "id": 7,\n    "roles": [\n      "admin",\n      "dev"\n    ]\n  }\n}',
    );
  });

  it('gives JSON stored indented before 1.3.5 back unchanged', () => {
    const indented =
      '{\n  "items": [],\n  "level": "info",\n  "meta": {},\n  "user": {\n    "id": 7\n  }\n}';

    expect(formatLogMessage(indented).text).toBe(indented);
  });

  it('re-indents JSON sent with other spacing, and arrays', () => {
    expect(formatLogMessage('{"a": 1, "b": [ ], "c": { }}').text).toBe(
      '{\n  "a": 1,\n  "b": [],\n  "c": {}\n}',
    );
    expect(formatLogMessage('  [{"id":1},{"id":2}]\n').text).toBe(
      '[\n  {\n    "id": 1\n  },\n  {\n    "id": 2\n  }\n]',
    );
    expect(formatLogMessage('{\n\t"a":\r\n 1}').text).toBe('{\n  "a": 1\n}');
  });

  it('keeps numbers, escapes and punctuation inside strings as sent', () => {
    const formatted = formatLogMessage(
      '{"id":1234567890123456789,"amount":10.50,"big":1e400,"text":"a, b: {c} [d] \\"q\\" \\\\","u":"caf\\u00e9"}',
    );

    expect(formatted.text).toBe(
      '{\n  "id": 1234567890123456789,\n  "amount": 10.50,\n  "big": 1e400,\n  "text": "a, b: {c} [d] \\"q\\" \\\\",\n  "u": "caf\\u00e9"\n}',
    );
  });

  it('shows anything that is not one JSON object or array as stored', () => {
    for (const message of [
      'plain text',
      '{not json}',
      '{"open": "but cut',
      '{"a":1} trailing',
      '"just a string"',
      '42',
      '[1, 2',
      '{"a":1}{"b":2}',
      '',
      '{',
    ]) {
      expect(formatLogMessage(message)).toEqual({ text: message, isJson: false });
    }
  });

  it('shows a message over the size cap as stored', () => {
    const huge = `{"payload":"${'x'.repeat(MAX_FORMATTED_MESSAGE_CHARS)}"}`;

    expect(formatLogMessage(huge)).toEqual({ text: huge, isJson: false });
  });
});
