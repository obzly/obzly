// Builds the Logs search a click on the Web analytics page opens: the requests the clicked
// number counted. Panel keys are normalised (paths without their query, addresses cut to a
// /24, browsers instead of User-Agents), so each kind of key is turned back into what the
// logs hold, under the names the selected sources really log it as. What a search can't tell
// has no search (null), and what doesn't fit is left out with a note.
// backend/internal/features/webanalytics/logs_clicks_test.go runs these searches.
import type {
  WebAnalyticsAttribute,
  WebAnalyticsReport,
  WebAnalyticsRow,
  WebAnalyticsSource,
} from '../../../entity/webAnalytics';
import {
  MAX_SEARCH_NODES,
  type SearchNode,
  and,
  not,
  or,
  searchSize,
  searchText,
} from './searchNode';
import { type Markers, NO_USER_AGENT, browserMarkers, crawlerMarkers } from './userAgentMarkers';

type Maybe = SearchNode | undefined;

type LogsField =
  | 'client'
  | 'forwarded'
  | 'method'
  | 'path'
  | 'protocol'
  | 'status'
  | 'referrer'
  | 'userAgent'
  | 'host'
  | 'tls';

export type LogsPanel =
  | 'pages'
  | 'notFound'
  | 'static'
  | 'status'
  | 'referrers'
  | 'ips'
  | 'browsers'
  | 'crawlers'
  | 'vhosts'
  | 'methods'
  | 'protocols'
  | 'tls';

export type LogsTarget =
  { kind: 'all' } | { kind: 'failed' } | { kind: 'row'; panel: LogsPanel; key: string };

export type LogsReport = Pick<
  WebAnalyticsReport,
  'sources' | 'selected' | 'panels' | 'hosts' | 'ipMode' | 'excludeBots'
>;

export interface LogsSearch {
  query: string;
  /** What the search couldn't say, for the user. */
  notes: string[];
}

/** The report's names of the fields (backend schema.go). */
const REPORT_FIELDS: Record<LogsField, string> = {
  client: 'client_address',
  forwarded: 'forwarded',
  method: 'http_request_method',
  path: 'url_path',
  protocol: 'network_protocol_version',
  status: 'http_response_status_code',
  referrer: 'http_request_header_referer',
  userAgent: 'user_agent_original',
  host: 'server_address',
  tls: 'tls_protocol_version',
};

const OTHER_HOSTS = '(other hosts)';
const DIRECT = '(direct or none)';
/** The backend stores paths cut to this many characters. */
const MAX_PATH_LENGTH = 512;
/** Stands for an ID in a path: no real path has it. */
const ID = '\u0001';
/** How many other paths a search is told to leave out: the most that fit. */
const LOOKALIKE_TRIES = [8, 3, 0];
/** Addresses that can be a proxy's, whose forwarded address counts then (backend privateAddress). */
const PRIVATE_ADDRESS =
  /^(10\.|127\.|169\.254\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.|::1$|f[cd]|fe[89ab])/;
/** Fields whose addresses come with a port. */
const NAMES_WITH_PORT = ['downstream_remote_address', 'ClientAddr'];
/** Which identity counts when a log has the attributes of several (backend identitySQL). */
const IDENTITY_ORDER = ['obzly_source', 'k8s_workload', 'service', 'k8s_cluster', 'host'];

/** Where a source logs a field. */
type Place =
  | { kind: 'attribute'; name: string }
  /** nginx's "$request" in a field: "GET /cart HTTP/1.1". */
  | { kind: 'requestAttribute'; name: string }
  /** A key of a JSON message; list: its value is a list. */
  | { kind: 'json'; key: string; list: boolean }
  /** The request line inside a message, of an access-log line or of a JSON's "$request". */
  | { kind: 'requestJson' }
  | { kind: 'line' }
  | { kind: 'envoyLine' };

interface Identity {
  identifiedBy: string;
  attributes: WebAnalyticsAttribute[];
}

/** A search value, quoted when it has spaces, quotes or operators. */
export const quoteValue = (value: string): string =>
  value === '' || /[\s"():=<>!]/.test(value)
    ? `"${value.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"`
    : value;

const equal = (name: string, value: string) => `${name}=${quoteValue(value)}`;
const contains = (name: string, value: string) => `${name}:${quoteValue(value)}`;
const inMessage = (value: string) => `"${value.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"`;
const anyInMessage = (values: string[]) => or(...values.map(inMessage));
/** NOT over a field that can be missing would leave those logs out too. */
const without = (name: string, ...found: Maybe[]) => or(not(`${name}:*`), not(or(...found)));

const placeOf = (name: string): Place => {
  if (name === 'access-log line') return { kind: 'line' };
  if (name === 'Envoy log line') return { kind: 'envoyLine' };
  if (name === 'request') return { kind: 'requestAttribute', name };
  if (!name.startsWith('message JSON: ')) return { kind: 'attribute', name };
  const key = name.slice('message JSON: '.length);
  if (key === 'request') return { kind: 'requestJson' };
  return {
    kind: 'json',
    key: key.slice(key.lastIndexOf('.') + 1),
    list: key.startsWith('request.headers.'),
  };
};

const jsonEscape = (value: string) => JSON.stringify(value).slice(1, -1);

/** A JSON message is stored as it was sent or indented: with or without a space after the colon. */
const jsonStarts = (key: string, value: string, list = false): string[] => {
  const escaped = `${list ? '[' : ''}"${jsonEscape(value)}`;
  return [`"${key}":${escaped}`, `"${key}": ${escaped}`];
};
const jsonEquals = (key: string, value: string, list = false) =>
  jsonStarts(key, value, list).map((s) => `${s}"`);

const placesOf = (sources: WebAnalyticsSource[], field: LogsField): Place[] => {
  const name = REPORT_FIELDS[field];
  const names = sources.flatMap((s) =>
    s.allFields ? (s.allFields[name] ?? []) : s.fields[name] ? [s.fields[name]] : [],
  );
  return [...new Set(names)].map(placeOf);
};

/** "HTTP/1.1" and the like as a request line has them. */
const lineProtocols = (key: string): string[] =>
  /^HTTP\/[23]$/.test(key) ? [`${key}.0`, key] : [key];

/** ":id" parts of a path's own text, "" where an ID starts or ends it. */
const fixedParts = (key: string) => key.split(':id');

/** Whether a request for path other can match a search for path key's fixed parts. */
const looksLike = (key: string, other: string): boolean => {
  let from = 0;
  const text = other.split(':id').join(ID);
  for (const part of fixedParts(key)) {
    const at = text.indexOf(part, from);
    if (at < 0) return false;
    from = at + part.length;
  }
  return true;
};

interface PathOptions {
  get: boolean;
  /** The key is also written with a slash at its end. */
  slash: boolean;
  /** Other paths of the report, the most of them to leave out, and what to do when there are more. */
  others: string[];
  most: number;
  onMore: () => void;
}

/** The search for path key at one place. */
const pathAt = (place: Place, key: string, options: PathOptions): Maybe => {
  const { get, slash } = options;
  const others = options.others.filter((other) => other !== key);
  const atMost = <T>(found: T[]): T[] => {
    if (found.length > options.most) options.onMore();
    return found.slice(0, options.most);
  };
  const forms = (path: string) => (slash && path !== '/' ? [path, `${path}/`] : [path]);
  const cut = [...key].length >= MAX_PATH_LENGTH;
  const grouped = key.includes(':id');

  // How the place writes a path that starts right here, and how one ends.
  let starts: (path: string) => string[];
  let find: (text: string) => string;
  let ends: string[];
  switch (place.kind) {
    case 'attribute':
      starts = (path) => [path];
      find = (text) => contains(place.name, text);
      ends = ['?', ';'];
      break;
    case 'json':
      starts = (path) => jsonStarts(place.key, path);
      find = inMessage;
      ends = ['"', '?', ';'];
      break;
    case 'requestAttribute':
      starts = (path) => [`${get ? 'GET ' : ' '}${path}`];
      find = (text) => contains(place.name, text);
      ends = [' ', '?', ';'];
      break;
    default: {
      const inJson = place.kind === 'requestJson';
      const before = inJson ? '"' : '] "';
      starts = (path) => [`${get ? `${before}GET ` : ' '}${inJson ? jsonEscape(path) : path}`];
      find = inMessage;
      ends = [' ', '?', ';'];
    }
  }
  const whole = (path: string): SearchNode[] =>
    forms(path).flatMap((form) => [
      ...(place.kind === 'attribute' ? [equal(place.name, form)] : []),
      ...ends
        // ";jsessionid" follows the path itself.
        .filter((end) => end !== ';' || form === path)
        .flatMap((end) => starts(form).map((start) => find(start + end))),
    ]);

  if (cut) return or(...starts(key).map(find));
  if (!grouped) {
    if (place.kind !== 'attribute') return or(...whole(key));
    // Only an attribute's own start can't be searched for: /shop/cart?x=1 has "/cart?" too.
    const longer = atMost(
      others
        .map((other) => forms(other).filter((form) => forms(key).some((own) => form.endsWith(own))))
        .filter((found) => found.length > 0),
    );
    const [exact, asked] = [true, false].map((isExact) =>
      whole(key).filter(
        (node) => (typeof node === 'string' && node.startsWith(`${place.name}=`)) === isExact,
      ),
    );
    return or(
      ...exact,
      and(
        or(...asked),
        not(or(...longer.flatMap((found) => found.map((form) => find(`${form}?`))))),
      ),
    );
  }

  const [first, ...rest] = fixedParts(key);
  const last = rest.pop();
  const ending = (part: string) =>
    or(
      ...(place.kind === 'attribute' ? [find(part)] : []),
      ...(place.kind === 'attribute'
        ? []
        : forms(part).flatMap((form) =>
            ends.filter((end) => end !== ';').map((end) => find(form + end)),
          )),
    );
  const sample = `${key.split(':id').join(ID)}${slash ? '/' : ''}`;
  const unwanted = atMost(
    others.filter((other) => looksLike(key, other) || looksLike(key, `${other}/`)),
  ).flatMap((other): Maybe[] => {
    if (!other.includes(':id')) return [not(or(...whole(other)))];
    const own = fixedParts(other)
      .filter((part) => part.length > 1 && !sample.includes(part))
      .sort((a, b) => b.length - a.length)[0];
    if (!own) return [];
    return [not(other.endsWith(own) ? ending(own) : find(own))];
  });
  return and(
    or(...starts(first).map(find)),
    ...rest.filter((part) => part.length > 1).map(find),
    last && last.length > 0 ? ending(last) : undefined,
    ...unwanted,
  );
};

/** The texts an address of this key contains; undefined when that says nothing ("0:0:0::/48"). */
const addressParts = (key: string): string[] | undefined => {
  if (key.endsWith('.0/24')) return [key.slice(0, -'0/24'.length)];
  if (!key.endsWith('::/48')) return [key];
  const groups = key.slice(0, -'::/48'.length).split(':');
  const kept = [...groups];
  while (kept.length && kept[kept.length - 1] === '0') kept.pop();
  if (kept.length === 0) return undefined;
  // 2001:db8::1 and 2001:db8:0:5::1 are both in 2001:db8:0::/48.
  const parts = [`${groups.join(':')}:`];
  for (let n = kept.length; n < groups.length; n++) parts.push(`${groups.slice(0, n).join(':')}::`);
  return parts;
};

/** 3.0.11. is also the end of 203.0.11.: the digits that can stand before an IPv4 address's first number. */
const digitsBefore = (key: string): string[] => {
  const first = /^(\d+)\.\d+\.\d+\./.exec(key)?.[1];
  if (!first) return [];
  if (first.length === 1) return [...'0123456789'];
  return first.length === 2 ? ['1', ...(Number(first) <= 55 ? ['2'] : [])] : [];
};

const addressAt = (
  place: Place,
  key: string,
  full: boolean,
  exact: boolean,
  list: boolean,
): Maybe => {
  const parts = addressParts(key);
  if (!parts) return undefined;
  const find = (text: string) =>
    place.kind === 'attribute' ? contains(place.name, text) : inMessage(text);
  const start = key.endsWith('.0/24') ? parts[0] : key;
  const longer = exact
    ? not(or(...digitsBefore(key).map((digit) => find(digit + start))))
    : undefined;
  if (!full) {
    const texts =
      place.kind === 'json' && !list ? parts.flatMap((part) => jsonStarts(place.key, part)) : parts;
    const anchored = place.kind === 'json' && !list;
    return and(or(...texts.map(find)), anchored ? undefined : longer);
  }
  const v6 = key.includes(':');
  switch (place.kind) {
    case 'attribute': {
      const inside = or(
        ...(NAMES_WITH_PORT.includes(place.name) ? [find(v6 ? `[${key}]` : `${key}:`)] : []),
        ...(list ? [find(`${key},`), find(`, ${key}`)] : []),
      );
      return or(equal(place.name, key), inside && and(inside, longer));
    }
    case 'json':
      return or(
        ...jsonEquals(place.key, key).map(find),
        ...(list ? [and(or(find(`${key},`), find(`, ${key}`)), longer)] : []),
      );
    default:
      return list || place.kind === 'envoyLine'
        ? and(
            anyInMessage([`"${key}"`, `"${key},`, `, ${key}`, v6 ? `"[${key}]` : `"${key}:`]),
            longer,
          )
        : and(inMessage(`${key} - `), longer);
  }
};

class SearchBuilder {
  readonly notes: string[] = [];
  private similar = false;
  private otherAgents = false;
  private readonly sources: WebAnalyticsSource[];
  private readonly protocols: string[];

  constructor(
    private readonly report: LogsReport,
    private readonly host: string,
  ) {
    this.sources = report.sources.filter((s) => report.selected.includes(s.key));
    const seen = report.panels.protocols.map((r) => r.key).filter((p) => p.startsWith('HTTP/'));
    this.protocols = (seen.length ? seen : ['HTTP/1.1']).slice(0, 5).flatMap(lineProtocols);
  }

  build(target: LogsTarget): LogsSearch | null {
    const hidden = this.crawlersHidden(target);
    let value: Maybe;
    let conditions: Maybe;
    if (target.kind === 'row') {
      if (target.panel === 'pages') conditions = this.openedPages();
      if (target.panel === 'notFound') conditions = this.status('404');
      if (target.panel === 'referrers') conditions = this.notItsOwnReferrer(target.key);
    }
    const scope = this.scope();
    const host =
      this.host && !(target.kind === 'row' && target.panel === 'vhosts')
        ? this.hostIs(this.host)
        : undefined;
    if (target.kind === 'all') value = this.requests([]);
    else if (target.kind === 'failed') {
      // Only of access logs: other logs have a status as well.
      conditions = this.requests(['status']);
      const others = searchSize(scope) + searchSize(host) + searchSize(conditions);
      value = this.failed(MAX_SEARCH_NODES - 4 - Math.min(24, others));
    } else {
      for (const most of LOOKALIKE_TRIES) {
        this.similar = false;
        value = this.row(target.panel, target.key, most);
        if (searchSize(and(value, scope, host, conditions)) <= MAX_SEARCH_NODES) break;
      }
    }
    if (value === undefined) return null;

    let search = value;
    const add = (node: Maybe): boolean => {
      const next = and(search, node);
      if (next === undefined || searchSize(next) > MAX_SEARCH_NODES) return false;
      search = next;
      return true;
    };
    if (this.host && target.kind === 'row' && target.panel === 'vhosts') {
      // The list shows the picked host only.
    } else if (this.host && (host === undefined || !add(host))) {
      this.notes.push('The search has no room for the host, so Logs shows every host.');
    }
    if (scope && !add(scope)) {
      this.notes.push('The search has no room for the picked sources, so Logs shows every source.');
    }
    if (conditions && !add(conditions)) {
      this.notes.push(
        target.kind === 'row' && target.panel === 'pages'
          ? 'Redirects, 404s and other methods than GET can be in the list too.'
          : 'The list can have other requests too.',
      );
    }
    if (hidden) this.leaveOutCrawlers(add);
    if (target.kind === 'row') {
      const { panel, key } = target;
      const requests = this.requests(
        panel === 'notFound' ? ['status', 'path'] : this.implied(panel),
      );
      if (requests && !add(requests)) {
        this.notes.push('Logs that are not requests can be in the list too.');
      }
      if (['pages', 'notFound', 'static'].includes(panel) && key.includes(':id')) {
        this.notes.push(
          'IDs in the path are matched by the text around them, so similar paths can be in the list too.',
        );
      } else if (this.similar) {
        this.notes.push('Requests of similar paths can be in the list too.');
      }
      if (this.otherAgents) {
        this.notes.push('Requests of other browsers or crawlers can be in the list too.');
      }
      if (panel === 'ips' && PRIVATE_ADDRESS.test(key) && this.places('forwarded').length > 0) {
        this.notes.push('Requests this address passed on for others can be in the list too.');
      }
    }
    return { query: searchText(search), notes: this.notes };
  }

  private places(field: LogsField): Place[] {
    return placesOf(this.sources, field);
  }

  private at(field: LogsField, find: (place: Place) => Maybe): Maybe {
    return or(...this.places(field).map(find));
  }

  private crawlersHidden(target: LogsTarget): boolean {
    if (target.kind !== 'row') return false;
    if (target.panel === 'browsers') return true;
    return (
      this.report.excludeBots &&
      ['pages', 'notFound', 'static', 'referrers', 'ips'].includes(target.panel)
    );
  }

  private implied(panel: LogsPanel): LogsField[] {
    if (panel === 'pages' || panel === 'static') return ['path'];
    return panel === 'status' ? ['status'] : [];
  }

  /** Only access logs: a status and a path (or method). implied: what the search already asks for. */
  private requests(implied: LogsField[]): Maybe {
    const statuses = this.places('status');
    const asked = this.places('path').length ? this.places('path') : this.places('method');
    const names = (places: Place[]) =>
      or(...places.map((p) => ('name' in p ? `${p.name}:*` : undefined)));
    const keys = (places: Place[]) =>
      or(
        ...places.map((p) =>
          p.kind === 'json'
            ? inMessage(`"${p.key}":`)
            : p.kind === 'requestJson'
              ? inMessage('"request":')
              : undefined,
        ),
      );
    const inLine = statuses.some((p) => p.kind === 'line' || p.kind === 'envoyLine');
    const inJson = keys(statuses);
    const inFields = names(statuses);
    const alone =
      [inLine, inJson !== undefined, inFields !== undefined].filter(Boolean).length === 1;
    const both = (find: (places: Place[]) => Maybe) =>
      and(
        alone && implied.includes('status') ? undefined : find(statuses),
        alone && implied.includes('path') ? undefined : find(asked),
      );
    return or(
      inFields && both(names),
      inJson && both(keys),
      inLine && !(alone && implied.length)
        ? anyInMessage(this.protocols.map((p) => ` ${p}" `))
        : undefined,
    );
  }

  /** A status code, or the codes that start with a digit where a search can say so. */
  private statusAt(place: Place, code: string): string[] {
    const whole = code.length === 3;
    switch (place.kind) {
      case 'attribute':
        return whole ? [equal(place.name, code)] : [];
      case 'json':
        return [`"${place.key}":`, `"${place.key}": `].flatMap((start) =>
          (whole
            ? [`${start}${code}`, `${start}"${code}"`]
            : [`${start}${code}`, `${start}"${code}`]
          ).map(inMessage),
        );
      case 'line':
      case 'envoyLine':
        // After the protocol: ingress-nginx's request length can be 404 as well.
        return this.protocols.map((p) => inMessage(`${p}" ${code}${whole ? ' ' : ''}`));
      default:
        return [];
    }
  }

  private status(code: string): Maybe {
    return this.at('status', (place) => or(...this.statusAt(place, code)));
  }

  private failed(room: number): Maybe {
    const codes = this.report.panels.status.filter((r) => Number(r.key) >= 400).map((r) => r.key);
    const places = this.places('status');
    const texts = places
      .filter((p) => p.kind !== 'attribute')
      .flatMap((p) => ['4', '5'].flatMap((digit) => this.statusAt(p, digit)));
    let found = or(...texts);
    const names = places.filter((p) => p.kind === 'attribute');
    if (names.length === 0) return found;
    let left = 0;
    for (const code of codes) {
      const next = or(found, ...names.flatMap((p) => this.statusAt(p, code)));
      if (searchSize(next) > room) left++;
      else found = next;
    }
    if (left > 0) this.notes.push('Only the most frequent error codes fit in the search.');
    return (
      found ?? or(...names.flatMap((p) => ['404', '500'].flatMap((code) => this.statusAt(p, code))))
    );
  }

  /** What the Requested URLs list leaves out besides crawlers. */
  private openedPages(): Maybe {
    const { panels } = this.report;
    const codes = panels.status
      .map((r) => r.key)
      .filter((code) => code === '404' || (code.startsWith('3') && code !== '304'));
    const statuses = this.places('status').flatMap((place): Maybe[] =>
      place.kind === 'attribute'
        ? codes.map((code) => `${place.name}!=${code}`)
        : [not(or(...codes.flatMap((code) => this.statusAt(place, code))))],
    );
    // A request line in a message is searched with its GET (see pathAt).
    const inLine = this.places('path').every((p) => p.kind !== 'attribute' && p.kind !== 'json');
    const get =
      inLine || !panels.methods.some((r) => r.key !== 'GET') ? undefined : this.methodIs('GET');
    return and(get, ...statuses);
  }

  private methodIs(method: string): Maybe {
    return this.at('method', (place) => {
      switch (place.kind) {
        case 'attribute':
          return equal(place.name, method);
        case 'requestAttribute':
          return contains(place.name, `${method} `);
        case 'json':
          return anyInMessage(jsonEquals(place.key, method));
        case 'requestJson':
          return anyInMessage(jsonStarts('request', `${method} `));
        default:
          return inMessage(`] "${method} `);
      }
    });
  }

  private hostIs(host: string): Maybe {
    if (host === OTHER_HOSTS) return undefined;
    const names = [host, `${host}:443`, `${host}:80`];
    return this.at('host', (place) => {
      switch (place.kind) {
        case 'attribute':
          return or(...names.map((name) => equal(place.name, name)));
        case 'json':
          return anyInMessage(names.flatMap((name) => jsonEquals(place.key, name)));
        case 'envoyLine':
          return anyInMessage(names.map((name) => `"${name}"`));
        default:
          return anyInMessage([`${host}:443 `, `${host}:80 `]);
      }
    });
  }

  private notItsOwnReferrer(site: string): Maybe {
    if (!this.report.hosts.some((h) => h.host === site)) return undefined;
    return and(
      ...this.places('host').map((place) =>
        place.kind === 'attribute'
          ? `${place.name}!=${quoteValue(site)}`
          : place.kind === 'json'
            ? not(anyInMessage(jsonEquals(place.key, site)))
            : not(inMessage(place.kind === 'envoyLine' ? `"${site}"` : `${site}:443 `)),
      ),
    );
  }

  /**
   * "-", or no referrer where the server logs them: JSON logs leave out a header that wasn't sent
   * or write it empty (backend emptyRefererSQL and referrerSQL).
   */
  private noReferrer(): Maybe {
    const places = this.places('referrer');
    const dash = or(
      ...places.map((place) => {
        if (place.kind === 'attribute') return equal(place.name, '-');
        if (place.kind === 'json') return anyInMessage(jsonEquals(place.key, '-', place.list));
        return inMessage(' "-" "');
      }),
    );
    // A text line always has one; a source without any isn't counted.
    const canBeMissing =
      places.length > 0 &&
      places.every((place) => place.kind === 'attribute' || place.kind === 'json') &&
      this.sources.every((source) => placesOf([source], 'referrer').length > 0);
    if (!canBeMissing) return dash;
    const keys = places.flatMap((place) => (place.kind === 'json' ? [place.key] : []));
    const names = places.flatMap((place) => (place.kind === 'attribute' ? [place.name] : []));
    const agents = this.places('userAgent').flatMap((place) =>
      place.kind === 'attribute' ? [`${place.name}:*`] : [],
    );
    return or(
      dash,
      ...keys.map((key) =>
        anyInMessage([`"${key}":""`, `"${key}": ""`, `"${key}":null`, `"${key}": null`]),
      ),
      and(
        ...keys.map((key) => not(inMessage(`"${key}":`))),
        ...names.map((name) => not(`${name}:*`)),
        // Without a User-Agent either, a line is of a format that has no referrer.
        keys.length === 0 ? or(...agents) : undefined,
      ),
    );
  }

  /** One value of a field with a few spellings. */
  private oneOf(field: LogsField, values: string[]): Maybe {
    return this.at(field, (place) =>
      place.kind === 'attribute'
        ? or(...values.map((value) => equal(place.name, value)))
        : place.kind === 'json'
          ? anyInMessage(values.flatMap((value) => jsonEquals(place.key, value)))
          : undefined,
    );
  }

  /** Sources that log it under several names repeat the search: then the busiest of exclude that fit. */
  private userAgent({ include, exclude }: Markers): Maybe {
    const places = this.places('userAgent');
    const finds = places
      .filter((place) => place.kind === 'attribute')
      .map((place) => (text: string) => contains(place.name, text));
    if (places.some((place) => place.kind !== 'attribute')) finds.push(inMessage);
    const leavingOut = (texts: string[]) =>
      or(...finds.map((find) => and(or(...include.map(find)), not(or(...texts.map(find))))));
    let kept = exclude.length;
    while (kept > 0 && searchSize(leavingOut(exclude.slice(0, kept))) > MAX_SEARCH_NODES) kept--;
    this.otherAgents = kept < exclude.length;
    return leavingOut(exclude.slice(0, kept));
  }

  /** No User-Agent at all is a "-", which only a search of its own field tells apart. */
  private noUserAgentAt(place: Place): Maybe {
    if (place.kind === 'attribute') return equal(place.name, '-');
    if (place.kind === 'json') return anyInMessage(jsonEquals(place.key, '-', place.list));
    return inMessage(place.kind === 'envoyLine' ? '"-" "' : ' "-" "-"');
  }

  private leaveOutCrawlers(add: (node: Maybe) => boolean): void {
    const names = (this.report.panels.crawlers ?? []).map((r) => r.key);
    const places = this.places('userAgent');
    const leaveOut = (chosen: string[]) =>
      and(
        ...places.map((place) => {
          const found = chosen.flatMap((name) =>
            name === NO_USER_AGENT
              ? [this.noUserAgentAt(place)]
              : (crawlerMarkers(name, [])?.include ?? []).map((marker) =>
                  place.kind === 'attribute' ? contains(place.name, marker) : inMessage(marker),
                ),
          );
          if (found.length === 0) return undefined;
          return place.kind === 'attribute' ? without(place.name, ...found) : not(or(...found));
        }),
      );
    // The busiest ones that fit.
    let count = names.length;
    while (count > 0 && !add(leaveOut(names.slice(0, count)))) count--;
    if (count < names.length || names.includes('Other')) {
      this.notes.push('Requests of some crawlers can be in the list too.');
    }
  }

  /** most: how many other paths or addresses may be left out by name. */
  private row(panel: LogsPanel, key: string, most: number): Maybe {
    const { panels, ipMode } = this.report;
    const keys = (rows: WebAnalyticsRow[]) => rows.map((r) => r.key);
    switch (panel) {
      case 'pages':
      case 'notFound':
      case 'static': {
        const others = [
          ...new Set([...keys(panels[panel]), ...(panel === 'notFound' ? [] : keys(panels.pages))]),
        ];
        return this.at('path', (place) =>
          pathAt(place, key, {
            get: panel === 'pages',
            slash: panel !== 'static',
            others,
            most,
            onMore: () => (this.similar = true),
          }),
        );
      }
      case 'status':
        return this.status(key);
      case 'referrers':
        if (key === DIRECT) return this.noReferrer();
        return this.at('referrer', (place) => {
          const texts = [`://${key}/`, `://${key}:`];
          if (place.kind === 'attribute') {
            return or(
              ...texts.map((text) => contains(place.name, text)),
              equal(place.name, `https://${key}`),
              equal(place.name, `http://${key}`),
            );
          }
          return anyInMessage(
            [...texts, `://${key}"`].flatMap((text) => [`"https${text}`, `"http${text}`]),
          );
        });
      case 'ips': {
        if (ipMode === 'hash') return undefined;
        const full = ipMode === 'full';
        return or(
          this.at('client', (place) => addressAt(place, key, full, most > 0, false)),
          // A private address is never the forwarded one that counts.
          PRIVATE_ADDRESS.test(key)
            ? undefined
            : this.at('forwarded', (place) => addressAt(place, key, full, most > 0, true)),
        );
      }
      case 'browsers': {
        const markers = browserMarkers(
          key,
          panels.browsers.map((r) => r.key),
        );
        return markers ? this.userAgent(markers) : undefined;
      }
      case 'crawlers': {
        if (key === NO_USER_AGENT)
          return this.at('userAgent', (place) => this.noUserAgentAt(place));
        const markers = crawlerMarkers(
          key,
          (panels.crawlers ?? []).map((r) => r.key),
        );
        return markers ? this.userAgent(markers) : undefined;
      }
      case 'vhosts':
        return this.hostIs(key);
      case 'methods':
        return this.methodIs(key);
      case 'protocols': {
        const written = lineProtocols(key);
        const bare = written.map((p) => p.replace(/^HTTP\//, ''));
        return this.at('protocol', (place) => {
          switch (place.kind) {
            case 'attribute':
              return or(...[...new Set([...written, ...bare])].map((p) => equal(place.name, p)));
            case 'requestAttribute':
              return or(...written.map((p) => contains(place.name, ` ${p}`)));
            case 'json':
              return anyInMessage(
                [...new Set([...written, ...bare])].flatMap((p) => jsonEquals(place.key, p)),
              );
            default:
              return anyInMessage(written.map((p) => ` ${p}"`));
          }
        });
      }
      case 'tls': {
        const version = /^TLSv(.+)$/.exec(key)?.[1];
        return this.oneOf(
          'tls',
          version ? [key, version, `TLS ${version}`, `TLS${version}`] : [key],
        );
      }
    }
  }

  /** The selected sources' logs; undefined when that is every one. */
  private scope(): Maybe {
    const identities = (sources: WebAnalyticsSource[]): Identity[] =>
      sources.flatMap((s) => [
        { identifiedBy: s.identifiedBy, attributes: s.identity },
        ...(s.merged ?? []).map((m) => ({ identifiedBy: m.identifiedBy, attributes: m.identity })),
      ]);
    const picked = identities(this.sources);
    const others = identities(
      this.report.sources.filter((s) => !this.report.selected.includes(s.key)),
    );
    if (others.length === 0 || picked.length === 0) return undefined;
    const only = or(...picked.map((identity) => identityClause(identity, others)));
    // Naming the few that aren't picked can be shorter.
    if (
      others.every(
        (other) => other.attributes.length > 0 && picked.every((p) => !includes(p, other)),
      )
    ) {
      const rest = and(...others.map((other) => notIdentity(other.attributes)));
      if (searchSize(rest) < searchSize(only)) return rest;
    }
    return only;
  }
}

const rank = (identity: Identity) => {
  const at = IDENTITY_ORDER.indexOf(identity.identifiedBy);
  return at < 0 ? IDENTITY_ORDER.length : at;
};

/** Attributes of a that b doesn't have; undefined when they contradict each other. */
const beyond = (a: Identity, b: Identity): WebAnalyticsAttribute[] | undefined => {
  const extra: WebAnalyticsAttribute[] = [];
  for (const attribute of a.attributes) {
    const same = b.attributes.find((other) => other.name === attribute.name);
    if (!same) extra.push(attribute);
    else if (same.value !== attribute.value) return undefined;
  }
  return extra;
};

/** Whether logs of identity a can have all attributes of b. */
const includes = (a: Identity, b: Identity): boolean => {
  const extra = beyond(b, a);
  if (extra === undefined) return false;
  return rank(a) < rank(b) || extra.length === 0;
};

const notIdentity = (attributes: WebAnalyticsAttribute[]): Maybe =>
  or(...attributes.map((a) => `${a.name}!=${quoteValue(a.value)}`));

/** An identity's logs, without those counted as another one that has its attributes too. */
const identityClause = (identity: Identity, others: Identity[]): Maybe => {
  if (identity.attributes.length === 0) {
    return and(
      ...['obzly_source', 'service_name', 'k8s_cluster_name', 'host_name'].map((name) =>
        not(`${name}:*`),
      ),
    );
  }
  const apart = others
    .filter((other) => other.attributes.length > 0 && includes(other, identity))
    .map((other) => beyond(other, identity) ?? [])
    .filter((extra) => extra.length > 0);
  return and(...identity.attributes.map((a) => equal(a.name, a.value)), ...apart.map(notIdentity));
};

/** The search a click opens; null when no search can tell those requests apart. */
export const logsSearchFor = (
  target: LogsTarget,
  report: LogsReport,
  host = '',
): LogsSearch | null => new SearchBuilder(report, host).build(target);

/** The Logs time preset closest to a Web analytics range (Logs presets stop at 72 h). */
export const logsPresetFor = (rangeMs: number): string => {
  const presets: [number, string][] = [
    [15 * 60_000, '15m'],
    [3_600_000, '1h'],
    [86_400_000, '24h'],
    [72 * 3_600_000, '72h'],
  ];
  return (presets.find(([ms]) => rangeMs <= ms) ?? presets[presets.length - 1])[1];
};
