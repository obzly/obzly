// The same rules as backend/internal/features/rum/core/mask.go and, for texts,
// receiving/text.go. Both sides run the shared cases in rum/core/testdata. The
// server's masking decides what is stored; here, less leaves the browser.

const MAX_PATH = 512;
const UUID = /^[\da-f]{8}(-[\da-f]{4}){3}-[\da-f]{12}$/i;

const isId = (text: string): boolean =>
  UUID.test(text) ||
  (/\d/.test(text) &&
    (/^(\d+|[\da-f]{8,})$/i.test(text) || (text.length >= 20 && /[a-z]/i.test(text))));

// "lodash@4.17.21", "vue@3.4.0-beta.1": what follows the @ is no mail server.
// One way only to match any digits: a choice would take exponential time.
const VERSION = /^\d+(\.\d+){1,2}(-[a-z]+\d*(\.\d+)*)?$/i;

const maskSegment = (segment: string): string => {
  let plain = segment;
  try {
    plain = decodeURIComponent(segment);
  } catch {
    // Not valid percent-encoding: judged as it is.
  }
  const at = plain.indexOf('@');
  if (at >= 0) return at && VERSION.test(plain.slice(at + 1)) ? segment : '{email}';
  return isId(plain) ? '{id}' : segment;
};

export const maskPath = (path: string): string =>
  path[0] === '/'
    ? path.split(/[?#]/, 1)[0].split('/').map(maskSegment).join('/').slice(0, MAX_PATH)
    : '/';

/** A request's address without query, hash or credentials: only the path on the page's own site. */
export const maskUrl = (url: URL, pageOrigin: string): string => {
  const path = maskPath(url.pathname);
  return url.origin === pageOrigin ? path : (url.origin + path).slice(0, MAX_PATH);
};

const maskTextUrl = (found: string): string => {
  // A stack frame's ":line:column" stays; without a path, ":8080" is a port.
  const [, address, position] = /^(https?:\/\/[^/?#]+\/.*?)((?::\d+){0,2})$/i.exec(found) ?? [
    '',
    found,
    '',
  ];
  try {
    const url = new URL(address);
    const file = url.pathname.slice(url.pathname.lastIndexOf('/') + 1);
    let path = maskPath(url.pathname);
    // A hashed bundle name looks like an id, and a stack is useless without it.
    if (/\.[cm]?[jt]sx?$/i.test(file) && !path.endsWith(file)) {
      path = path.slice(0, path.lastIndexOf('/') + 1) + file;
    }
    return url.origin + path + position;
  } catch {
    return '{url}';
  }
};

/** An address without its scheme or host, as a dev server's stack frames have them. */
const maskRelative = (found: string): string =>
  found.replace(/[?#].*$/, '') + (/(:\d+){2}$/.exec(found)?.[0] ?? '');

const maskDigits = (line: string): string => {
  const isFrame = /^\s*at\s|:\d+:\d+\)?\s*$/.test(line);
  return line.replace(/:?\d(?:[ -]?\d){11,}|:?\d{6,}/g, (digits) => {
    if (digits[0] !== ':') return '{number}';
    // A minified bundle is one line, with columns in the millions.
    return isFrame && digits.length <= 9 ? digits : ':{number}';
  });
};

/**
 * Error messages and stacks: what a page may have put into them. Each pattern
 * takes time in proportion to the text, whatever a stranger writes there.
 */
export const maskText = (text: string): string =>
  text
    .replace(/\bhttps?:\/\/[^\s"'<>()]+/gi, maskTextUrl)
    .replace(/\/[^\s"'<>()?#/]*[?#][^\s"'<>()]*/g, maskRelative)
    .replace(/(?:[?&][\w.\-%[\]]+|#[\w.\-%]+)=[^\s"]*/g, '')
    .replace(/(^|[^\w-])eyJ[\w-]{5,}(?:\.[\w-]*)+/g, '$1{token}')
    .replace(
      /\b(authorization\\*["']?\s*[:=]\s*\\*["']?(?:bearer|basic)[ \t]+)[^\s"'\\]+/gi,
      '$1{token}',
    )
    // "Basic authentication failed" is no credential, nor is any other word.
    .replace(
      /\b((?:bearer|basic)\s+)([\w.~+/=-]{16,})/gi,
      (found, scheme: string, value: string) =>
        /[\dA-Z._~+/=]/.test(value) ? scheme + '{token}' : found,
    )
    .replace(
      /((?:token|secret|password|passwd|pwd|api[_-]?key|session[_-]?id)(?:=|\\*["']\s*:\s*)\\*)(?:(")(?:[^"\\\n]|\\.)+|(')(?:[^'\\\n]|\\.)+)|((?:token|secret|password|passwd|pwd|api[_-]?key|session[_-]?id)=)[^\s"'&,;(){}[\]]+/gi,
      '$1$2$3$4{secret}',
    )
    // From the start of a word only: from every letter would take the square of its length.
    .replace(
      /(^|[^\w.%+-])[\w.%+-]+(?:@|%40)([a-z\d-]+(?:\.[a-z\d-]+)+)/gi,
      (found, before: string, domain: string) =>
        VERSION.test(domain) ? found : before + '{email}',
    )
    .split('\n')
    .map(maskDigits)
    .join('\n');

/** An element as web-vitals names it ("#id" or "div.class>img"), with generated ids masked. */
export const maskSelector = (selector: string): string =>
  selector
    .split('>')
    .map((part) =>
      part[0] === '#'
        ? '#' +
          part
            .slice(1)
            .replace(/[\da-f]{8}(-[\da-f]{4}){3}-[\da-f]{12}/gi, '{id}')
            .split(/([-_:.])/)
            .map(maskSegment)
            .join('')
        : part.split('.').map(maskSegment).join('.'),
    )
    .join('>')
    .slice(0, 200);
