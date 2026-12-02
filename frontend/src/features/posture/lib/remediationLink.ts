/**
 * The provider's remediation link, only when it is https with a host. It comes from
 * the probe's report or a Security Hub finding, which third parties can write, so
 * anything else (a look-alike sign-in page over http, odd schemes) is not shown.
 */
export const remediationLink = (raw?: string): { href: string; host: string } | undefined => {
  if (!raw) return undefined;
  try {
    const url = new URL(raw);
    if (url.protocol !== 'https:' || !url.hostname) return undefined;
    return { href: url.href, host: url.hostname };
  } catch {
    return undefined;
  }
};
