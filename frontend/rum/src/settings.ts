export interface Settings {
  /** Without a trailing slash: "https://obzly.example.com/ingest/us-east/v1/rum". */
  endpoint: string;
  key: string;
  release?: string;
  /** This file's address, to tell its own errors from the page's; "" when unknown. */
  script: string;
  /**
   * Whether the page's calls may pass through this script. Chrome hides
   * errors that come out of another site's script loaded without crossorigin,
   * so a failed request nobody handles would vanish from the page's own
   * unhandledrejection listeners.
   */
  mayWrap: boolean;
}

const SCRIPT = 'script[data-key^="obz_rum_"]';

/** The script tag's data attributes. Undefined when they don't add up. */
export const readSettings = (doc: Document, pageOrigin: string): Settings | undefined => {
  // currentScript is null when a loader added the script as a module.
  const current = doc.currentScript as HTMLScriptElement | null;
  // An <img name="currentScript"> in the page's content would take its place.
  const tag =
    current?.localName === 'script' ? current : doc.querySelector<HTMLScriptElement>(SCRIPT);
  const { key, site, release, endpoint } = tag?.dataset ?? {};
  if (!tag || !key?.startsWith('obz_rum_')) return;
  const base = new URL(endpoint || tag.src);
  if (!/^https?:$/.test(base.protocol)) return;
  // data-endpoint may be a path behind a proxy; the script's own path never counts.
  const root = base.origin + (endpoint ? base.pathname.replace(/\/+$/, '') : '');
  return {
    endpoint: `${root}${site ? `/ingest/${encodeURIComponent(site)}` : ''}/v1/rum`,
    key,
    release: release ? release.slice(0, 64) : undefined,
    // Bundled into the page's own script, every error would look like this file's.
    mayWrap:
      tag.crossOrigin !== null ||
      tag.type === 'module' ||
      !tag.src ||
      new URL(tag.src).origin === pageOrigin,
    script: /\/obzly-rum[^/]*\.js/.test(tag.src) ? tag.src : '',
  };
};
