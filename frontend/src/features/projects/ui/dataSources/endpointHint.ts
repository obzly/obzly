/**
 * A note for an http:// endpoint without a port: senders then use port 80, while
 * Obzly's own Service listens on 4005 (`http://obzly.obzly.svc:4005`). Behind a load
 * balancer port 80 can be right, so this only informs. The address the UI is open on works.
 */
export function endpointPortHint(endpoint: string, uiOrigin: string): string | undefined {
  const value = endpoint.trim().replace(/\/+$/, '');
  if (!/^http:\/\//i.test(value) || value === uiOrigin) return undefined;
  let host: string;
  try {
    host = new URL(value).host;
  } catch {
    return undefined;
  }
  // URL drops a typed :80, so look at what was typed.
  const typedHost = value.slice('http://'.length).split(/[/?#]/)[0];
  if (/:\d+$/.test(typedHost)) return undefined;
  return (
    `No port given, so data goes to port 80. Obzly itself listens on 4005: use ` +
    `http://${host}:4005 unless a load balancer or proxy answers on port 80.`
  );
}
