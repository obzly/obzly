export const MAX_SITES = 20;

export interface SiteProblem {
  /** The entry as typed. */
  site: string;
  message: string;
}

export interface ParsedSites {
  sites: string[];
  problems: SiteProblem[];
}

const LOCAL_HOSTS = ['localhost', '127.0.0.1'];
const LABEL = '[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?';
const HOST = new RegExp(`^${LABEL}(\\.${LABEL})*$`);

/** The site in the server's form (lower case, no default port), or what is wrong with it. */
const normalize = (
  entry: string,
  allowWildcard: boolean,
): { site: string } | { message: string } => {
  const match = /^(https?):\/\/(.*)$/i.exec(entry);
  if (!match) return { message: 'Start it with https://' };
  const scheme = match[1].toLowerCase();
  // Copying an address from the browser adds one slash at the end.
  let rest = match[2].replace(/\/$/, '');
  if (/[/?#]/.test(rest)) return { message: 'Leave out everything after the host name' };
  if (rest.includes('@')) return { message: 'Leave out the user name' };

  const wildcard = rest.startsWith('*.');
  if (rest.includes('*') && !allowWildcard) {
    return { message: 'Name each address in full, without *' };
  }
  if (wildcard) rest = rest.slice(2);
  if (rest.includes('*')) {
    return { message: 'A * can only stand for the first part, as in https://*.example.com' };
  }

  let url: URL;
  try {
    // Also turns an international name into the form browsers send.
    url = new URL(`${scheme}://${rest}`);
  } catch {
    return { message: "This isn't a valid address" };
  }
  if (!HOST.test(url.hostname)) return { message: "This isn't a valid address" };
  if (scheme === 'http' && (wildcard || !LOCAL_HOSTS.includes(url.hostname))) {
    return { message: 'Use https:// (http is only for localhost)' };
  }
  if (wildcard && !url.hostname.includes('.')) {
    return { message: 'Name a domain after the *, as in https://*.example.com' };
  }
  return { site: `${scheme}://${wildcard ? '*.' : ''}${url.host}` };
};

/** Reads the comma separated sites of one text input: trimmed, normalised, without repeats. */
export const parseSites = (text: string, allowWildcard = true): ParsedSites => {
  const sites: string[] = [];
  const problems: SiteProblem[] = [];
  for (const entry of text.split(/[\s,]+/).filter(Boolean)) {
    const result = normalize(entry, allowWildcard);
    if ('message' in result) problems.push({ site: entry, message: result.message });
    else if (!sites.includes(result.site)) sites.push(result.site);
  }
  return { sites, problems };
};

export const joinSites = (sites: string[] | null): string => (sites ?? []).join(', ');
