// Control, zero-width and bidi-override characters: a self-registered name could use
// them to hide or reorder text on the consent screen.
const HIDDEN_CHARS =
  // eslint-disable-next-line no-control-regex
  /[\u0000-\u001f\u007f-\u009f\u00ad\u200b-\u200f\u202a-\u202e\u2060-\u206f\ufeff]/g;

const MAX_TARGET_CHARS = 120;

/** A client's name as typed at registration, minus anything that hides text. */
export const consentClientName = (name: string): string =>
  name.replace(/\s+/g, ' ').replace(HIDDEN_CHARS, '').trim() || 'Unnamed app';

/**
 * Where the browser goes after the decision: the host for https, the origin for http
 * (loopback apps), and the whole URI for app schemes, whose host is often empty.
 */
export const consentRedirectTarget = (redirectUri: string): string => {
  let target = redirectUri;
  try {
    const url = new URL(redirectUri);
    if (url.protocol === 'https:' && url.host) target = url.host;
    else if (url.protocol === 'http:' && url.host) target = url.origin;
  } catch {
    /* shown as given */
  }
  target = target.replace(HIDDEN_CHARS, '');
  return target.length > MAX_TARGET_CHARS ? `${target.slice(0, MAX_TARGET_CHARS)}…` : target;
};
