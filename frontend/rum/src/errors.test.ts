import { runInNewContext } from 'node:vm';
import { describe, expect, it } from 'vitest';

import { describeError, isFrom, readError } from './errors';

const OWN = 'https://obzly.example.com/rum/v1/obzly-rum.js';

const describeValue = (value: unknown, fallback = '') =>
  describeError('error', readError(value, fallback), OWN);

describe('describeError', () => {
  it('takes name, message and stack, without query strings and own frames', () => {
    const error = new TypeError('x is not a function');
    error.stack = [
      'TypeError: x is not a function',
      `    at window.fetch (${OWN}:1:200)`,
      '    at pay (https://shop.example.com/checkout?token=abc:10:5)',
    ].join('\n');
    expect(describeValue(error)).toEqual({
      kind: 'error',
      name: 'TypeError',
      msg: 'x is not a function',
      stack: 'TypeError: x is not a function\n    at pay (https://shop.example.com/checkout:10:5)',
    });
  });

  it.each([
    [{ email: 'alex@example.com' }, '[object Object] was thrown'],
    [{ name: 'Alex Martin', message: 'my contact form text' }, '[object Object] was thrown'],
    [['Alex Martin'], '[object Array] was thrown'],
  ])('never reads what other objects hold: %j', (value, want) => {
    // Browsers put what an object says about itself into the event's text.
    expect(describeValue(value, 'uncaught exception: Alex Martin')).toEqual({
      kind: 'error',
      name: 'Error',
      msg: want,
    });
  });

  it('reads errors of every origin', () => {
    const errors: [unknown, string, string][] = [
      [new RangeError('out of stock'), 'RangeError', 'out of stock'],
      [new DOMException('no', 'AbortError'), 'AbortError', 'no'],
      [runInNewContext('new TypeError("another frame")'), 'TypeError', 'another frame'],
      [{ name: 'HttpError', message: 'status 500', stack: '' }, 'HttpError', 'status 500'],
    ];
    for (const [value, name, msg] of errors) {
      expect(describeValue(value)).toMatchObject({ name, msg });
    }
  });

  it.each([
    ['timeout', 'timeout'],
    [42, '42'],
    [null, 'null'],
    [Symbol('s'), 'Symbol(s)'],
  ])('describes a thrown %s', (value, want) => {
    expect(describeValue(value).msg).toBe(want);
  });

  it.each([undefined, null])(
    'keeps the event text when the browser hides the error: %s',
    (value) => {
      expect(describeValue(value, 'Script error.').msg).toBe('Script error.');
    },
  );

  it('cuts to the limits', () => {
    const error = new Error('m'.repeat(5000));
    error.name = 'n'.repeat(500);
    error.stack = 's'.repeat(50_000);
    const details = describeValue(error);
    expect([details.name.length, details.msg.length, details.stack?.length]).toEqual([
      100, 1024, 2048,
    ]);
    // Cut before anything goes through it.
    expect(readError(error, '').stack).toHaveLength(16_384);
  });

  it('leaves room for the frames after a long message', () => {
    const frame = '\n    at pay (https://shop.example.com/app.js:1:23)';
    const text = `Failed: ${'{"state":"new"}\n'.repeat(11)} alex.martin@example.com ${'x '.repeat(9000)}`;
    const error = new Error(text);
    error.stack = `Error: ${text}${frame}`;
    const { stack = '', msg } = describeValue(error);
    expect(stack).toHaveLength('Error: '.length + 200 + frame.length);
    expect(stack.endsWith(frame)).toBe(true);
    expect(stack).not.toContain('alex');
    expect(msg).toHaveLength(1024);

    // Firefox and Safari leave the message out.
    error.stack = 'pay@https://shop.example.com/app.js:1:23';
    expect(describeValue(error).stack).toBe(error.stack);
  });

  it('leaves no half of an email at the cut', () => {
    const text = `${'x '.repeat(505)}alex.martin@example.com`;
    expect(describeValue(new Error(text)).msg).toBe(`${'x '.repeat(505)}{email}`);
  });
});

describe('isFrom', () => {
  const from = (stack: string, own = OWN) => isFrom({ name: 'Error', msg: 'x', stack }, own);

  it("takes an error as this script's only when the page has no part in it", () => {
    const own = `Error: x\n    at a (${OWN}:1:2)\n    at b (${OWN}:1:9)`;
    expect(from(own)).toBe(true);
    expect(from(own, '')).toBe(false);
    // A page's own call that went through a wrapped function.
    expect(from(`${own}\n    at pay (https://shop.example.com/a.js:1:2)`)).toBe(false);
    expect(from(`b@https://shop.example.com/a.js:1:2\na@${OWN}:1:2`)).toBe(false);
    expect(from('Error: x\n    at <anonymous>:1:2')).toBe(false);
    expect(from('')).toBe(false);
  });
});
