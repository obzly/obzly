import { maskText } from './mask';

export interface ErrorDetails {
  kind: 'error' | 'rejection';
  name: string;
  msg: string;
  stack?: string;
}

export interface RawError {
  name: string;
  msg: string;
  stack: string;
}

const MAX_NAME = 100;
const MAX_MESSAGE = 1024;
// About 20 frames. More would fill what a browser lets a page send while it is left.
const MAX_STACK = 2048;
// Chrome's stack begins with the message, which may leave no room for the frames.
const MAX_STACK_MESSAGE = 200;
// Before anything goes through it: a message, and so the stack, can hold megabytes.
const MAX_RAW_STACK = 16_384;

const isError = (value: object): boolean =>
  value instanceof Error ||
  // From another frame, or made to look like one by a library.
  /^\[object (Error|DOMException)\]$/.test(Object.prototype.toString.call(value)) ||
  typeof (value as { stack?: unknown }).stack === 'string';

// A huge text costs nothing, and masking the double leaves no half of an email at the end.
const mask = (text: string, limit: number): string =>
  maskText(text.slice(0, 2 * limit)).slice(0, limit);

const shortenMessage = (stack: string, message: string): string => {
  if (message.length <= MAX_STACK_MESSAGE) return stack;
  // After the name.
  const at = stack.slice(0, 2 * MAX_STACK_MESSAGE).indexOf(message.slice(0, MAX_STACK_MESSAGE));
  return at >= 0 && stack.startsWith(message, at)
    ? stack.slice(0, at) + mask(message, MAX_STACK_MESSAGE) + stack.slice(at + message.length)
    : stack;
};

const textOf = (value: unknown): string => (typeof value === 'string' ? value : '');

/**
 * What a thrown or rejected value says about itself. Only errors are asked:
 * any other object isn't read, it may hold the visitor's data.
 */
export const readError = (value: unknown, fallback: string): RawError => {
  if (value === null || typeof value !== 'object') {
    // Chrome hides an error behind null, other browsers behind undefined.
    const text = value === undefined || value === null ? fallback : '';
    return { name: 'Error', msg: text || String(value), stack: '' };
  }
  const unread = `${Object.prototype.toString.call(value)} was thrown`;
  if (!isError(value)) return { name: 'Error', msg: unread, stack: '' };
  const { name, message, stack } = value as { name?: unknown; message?: unknown; stack?: unknown };
  return {
    name: textOf(name) || 'Error',
    msg: typeof message === 'string' ? message : fallback || unread,
    stack: shortenMessage(textOf(stack), textOf(message)).slice(0, MAX_RAW_STACK),
  };
};

export const describeError = (
  kind: ErrorDetails['kind'],
  { name, msg, stack }: RawError,
  ownScript: string,
): ErrorDetails => {
  const lines = stack.split('\n');
  // A page's request passes through this script: its frame only hides the caller's.
  const shown = lines.filter((line) => !ownScript || !line.includes(ownScript)).join('\n');
  return {
    kind,
    name: name.slice(0, MAX_NAME),
    msg: mask(msg, MAX_MESSAGE),
    stack: shown ? mask(shown, MAX_STACK) : undefined,
  };
};

/** Whether every stack frame with an address is in this script: a page's call may pass through it. */
export const isFrom = ({ stack }: RawError, ownScript: string): boolean => {
  const frames = stack.split('\n').filter((line) => line.includes('://'));
  return ownScript !== '' && frames.length > 0 && frames.every((line) => line.includes(ownScript));
};
