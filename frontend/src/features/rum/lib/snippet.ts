import {
  CONTROL_PLANE_URL,
  IS_CONTROL_PLANE,
  SITE_ID,
  getApplicationServer,
} from '../../../constants';

export interface SnippetTarget {
  /** Where visitors' browsers load the script from and send to. */
  address: string;
  /** Set when that address is a control plane that passes the data on. */
  siteId?: string;
  /** The address is a host of its own for visitors (RUM_PUBLIC_HOSTS). */
  isRumHost?: boolean;
}

/**
 * A private Site is reached through its control plane; a single install takes data itself.
 * rumHost is this deployment's RUM_PUBLIC_HOSTS, so it says nothing about another control plane.
 */
export const snippetTarget = (selectedSiteId?: string, rumHost?: string): SnippetTarget => {
  if (!IS_CONTROL_PLANE && CONTROL_PLANE_URL && SITE_ID) {
    return { address: CONTROL_PLANE_URL.replace(/\/+$/, ''), siteId: SITE_ID };
  }
  return {
    address: rumHost ? `https://${rumHost}` : new URL(getApplicationServer()).origin,
    ...(IS_CONTROL_PLANE && { siteId: selectedSiteId }),
    ...(rumHost && { isRumHost: true }),
  };
};

const attribute = (value: string): string =>
  value.replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;');

/**
 * crossorigin: without it Chrome hides failed requests that pass through the script from the
 * page's own error handlers, so the script leaves requests alone.
 */
export const installSnippet = (target: SnippetTarget, publicKey: string): string =>
  [
    `<script async src="${attribute(target.address)}/rum/v1/obzly-rum.js"`,
    '  crossorigin="anonymous"',
    ...(target.siteId ? [`  data-site="${attribute(target.siteId)}"`] : []),
    `  data-key="${attribute(publicKey)}"></script>`,
  ].join('\n');
