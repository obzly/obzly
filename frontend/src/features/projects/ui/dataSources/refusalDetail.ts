import type { RefusedSample, RefusedSource } from '../../../../entity/projects';

/** What a refusal means and what to do about it, per reason (logs_core error codes). */
export const REFUSAL_HELP: Record<string, { what: string; fix?: string }> = {
  MESSAGE_EMPTY: {
    what:
      'Log lines with an empty message, or only spaces and tabs. Containers print them between ' +
      'the parts of multi-line output such as stack traces, pretty-printed JSON or banners. ' +
      'They carry no content, so nothing is lost.',
    fix:
      'Regenerate the collector config from Data sources: Kubernetes and Docker configs now ' +
      'drop blank lines before sending them. Or stop the app printing them.',
  },
  BATCH_TOO_LARGE: {
    what: 'A whole request was over the size limit, so every record in it was refused.',
    fix:
      'Lower the sender’s batch size, or generate the collector config again: since v1.3.9 it sends ' +
      'at most 1,000 records.',
  },
  RATE_LIMIT_EXCEEDED: {
    what: 'Requests over the project’s ingest rate. Senders retry them, so they are late, not lost.',
    fix: 'Raise the project’s limit in its settings if the rate is expected.',
  },
  INGEST_BUFFER_FULL: {
    what: 'The ingest buffer was full for a moment. Senders retry, so the data is late, not lost.',
  },
  INGEST_UNAVAILABLE: {
    what: 'Ingest was briefly unavailable (a restart). Senders retry, so the data is late, not lost.',
  },
  RUM_ADDRESS_LIMIT: {
    what:
      'One visitor address sent more than its share: 20 requests or 50 events a second, 10% of ' +
      'the web app’s daily limit, or 16 uploads at once.',
    fix:
      'If many visitors are affected, they may all look like one address: check TRUSTED_PROXIES. ' +
      'Otherwise it is most likely a script or a bot, and nothing needs fixing.',
  },
  RUM_EVENT_LIMIT: {
    what:
      'Visitors sent more events a second than are taken: 100 for one web app, 10,000 for all web ' +
      'apps without rate limits together, or the organization plan’s logs per second limit.',
    fix:
      'Keep fewer sessions, under Real users, Web apps. Turning off a web app’s rate limits lifts ' +
      'only its own 100 a second.',
  },
  RUM_DAILY_LIMIT: {
    what:
      'A web app reached its daily limit, in events or in stored data (2 KB for each event of the ' +
      'limit). Collection starts again at 00:00 UTC.',
    fix: 'Raise its daily limit or keep fewer sessions, under Real users, Web apps.',
  },
  RUM_INVALID: {
    what:
      'Requests with a web app’s key that don’t come from Obzly’s browser script as it sends ' +
      'them: compressed, or not readable. The key is public, so anyone can send such requests.',
  },
  INVALID_TIMESTAMP: {
    what: 'Records dated outside what storage can hold.',
    fix: 'Check the sender’s clock and timestamp format.',
  },
};

const time = (iso?: string) => (iso ? Date.parse(iso) : Number.NaN);

const quote = (value: string) => (/^[\w.-]+$/.test(value) ? value : JSON.stringify(value));

/**
 * The Logs search that shows what a refused record's source logged around it: its pod (and
 * container), else its service and host, else its source name.
 */
export const logsAroundSearch = (sample: RefusedSample, source: RefusedSource): string => {
  const fields = sample.fields ?? {};
  const parts: string[] = [];
  const add = (name: string, value?: string) => {
    if (value) parts.push(`${name}=${quote(value)}`);
  };
  if (fields.k8s_pod_name) {
    add('k8s_namespace_name', fields.k8s_namespace_name);
    add('k8s_pod_name', fields.k8s_pod_name);
    add('k8s_container_name', fields.k8s_container_name);
  } else if (fields.service_name || source.location.serviceName) {
    add('service_name', fields.service_name ?? source.location.serviceName);
    add('host_name', fields.host_name ?? source.location.host);
  } else if (source.location.workload) {
    add('k8s_namespace_name', source.location.namespace);
    add(`k8s_${source.location.workloadKind ?? 'deployment'}_name`, source.location.workload);
  } else if (fields.host_name || source.location.host) {
    add('host_name', fields.host_name ?? source.location.host);
  }
  return parts.join(' ');
};

/** The record's own time when it has one that parses, else when it arrived. */
export const sampleTime = (sample: RefusedSample): number => {
  const own = time(sample.timestamp);
  return Number.isNaN(own) ? time(sample.receivedAt) : own;
};

/**
 * A link that opens Logs on the record's source one minute either side of it (the app's own
 * ?project=…&tab=search&q=…&from=…&to=… link), or undefined when nothing places it.
 */
export const logsAroundLink = (
  sample: RefusedSample,
  source: RefusedSource,
  projectId: string,
  siteId?: string,
): string | undefined => {
  const search = logsAroundSearch(sample, source);
  const at = sampleTime(sample);
  if (!search || Number.isNaN(at)) return undefined;
  const params = new URLSearchParams();
  if (siteId) params.set('site', siteId);
  params.set('project', projectId);
  params.set('tab', 'search');
  params.set('q', search);
  params.set('from', new Date(at - 60_000).toISOString());
  params.set('to', new Date(at + 60_000).toISOString());
  return `/?${params}`;
};

/** "from checkout, payments and 2 more", for a refusal's row. */
export const sourcesSummary = (sources: RefusedSource[] | undefined, shown = 2): string => {
  if (!sources?.length) return '';
  const names = sources.slice(0, shown).map((source) => source.name);
  const more = sources.length - names.length;
  return `from ${names.join(', ')}${more > 0 ? ` and ${more} more` : ''}`;
};

/** A sample's message: what a blank one was made of, else its text. */
export const sampleMessage = (sample: RefusedSample): string =>
  sample.blank !== undefined && sample.blank !== ''
    ? `(blank: ${sample.blank})`
    : (sample.message ?? '');
