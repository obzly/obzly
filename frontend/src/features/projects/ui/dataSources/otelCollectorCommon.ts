// Shared building blocks for the OTel-Collector-based data source configs.
// The exporter is OTLP/HTTP everywhere: it uses the same host/port as the UI,
// so whatever TLS or reverse proxy fronts that URL just works. OTLP/gRPC
// (port 4317) may not be exposed, and is plaintext unless the operator set
// OTLP_GRPC_TLS_CERT_FILE/_KEY_FILE.
import type { DataSourceField } from './types';

export const COLLECTOR_VERSION = '0.166.0';
export const COLLECTOR_IMAGE = `otel/opentelemetry-collector-contrib:${COLLECTOR_VERSION}`;

/** diskQueue: with a config whose extensions come from extensionsYaml({ fileStorageDir }). */
export function otlpHttpExporterYaml(
  baseUrl: string,
  options: { diskQueue?: boolean } = {},
): string {
  return `  otlp_http:
    endpoint: "${baseUrl}"
    headers:
      X-API-Key: "\${env:OBZLY_API_KEY}"${options.diskQueue ? `\n${diskQueueYaml('    ')}` : ''}
    # Uncomment if this endpoint uses a self-signed/internal CA cert:
    # tls:
    #   insecure_skip_verify: true`;
}

const GIB = 1024 ** 3;

export const DEFAULT_DISK_QUEUE_GIB = 1;

// The exporter's own queue is in memory and drops what doesn't fit, so a
// log burst that Obzly answers with 429/503 lost lines. Tested on
// otelcol-contrib 0.166.0.
export function diskQueueYaml(
  indent: string,
  gib = DEFAULT_DISK_QUEUE_GIB,
  options: { maxRequestBytes?: number } = {},
): string {
  return [
    '# When Obzly is busy or unreachable, data waits on disk and is sent later,',
    '# also after a restart. queue_size is in bytes and per signal (logs, traces,',
    '# metrics). With the queue full, log files are read later, but OTLP senders',
    '# time out and metrics get gaps. Data Obzly refuses is dropped, a deleted or',
    '# wrong API key included.',
    'sending_queue:',
    '  storage: file_storage/queue',
    '  sizer: bytes',
    `  queue_size: ${Math.round(gib * GIB)}`,
    '  block_on_overflow: true',
    ...(options.maxRequestBytes
      ? [
          '  # Splits what the batch processor made too large: Obzly refuses a request',
          '  # over 10 MB. (The collector warns about batching twice: this is why.)',
          '  batch:',
          '    flush_timeout: 200ms',
          '    sizer: bytes',
          '    min_size: 0',
          `    max_size: ${options.maxRequestBytes}`,
        ]
      : []),
    'retry_on_failure:',
    '  max_elapsed_time: 0s',
  ]
    .map((line) => indent + line)
    .join('\n');
}

// The queue's files, apart from the read offsets: they grow and are compacted.
export function queueStorageYaml(indent: string, directory: string): string {
  return [
    'file_storage/queue:',
    `  directory: ${directory}`,
    '  create_directory: true',
    '  # Starts with an empty queue if a crash of the machine damaged the file, and',
    '  # keeps the old one as *.backup (delete it yourself). Some damage it misses:',
    '  # if the collector stops with a database error, delete the files in here.',
    '  recreate: true',
    '  compaction:',
    `    directory: ${directory}`,
    '    # Gives the disk space back once a long queue has drained.',
    '    on_rebound: true',
    '    cleanup_on_start: true',
  ]
    .map((line) => indent + line)
    .join('\n');
}

// For file_log, journald and windows_event_log: without it they drop what
// memory_limiter refuses.
export function readerRetryYaml(indent: string): string {
  return [
    '# Waits, rather than losing lines, while the collector is short of memory.',
    'retry_on_failure:',
    '  enabled: true',
    '  max_elapsed_time: 0s',
  ]
    .map((line) => indent + line)
    .join('\n');
}

// The collector's own OTLP receiver has no authentication, so by default it
// only takes data from apps on the same machine.
export const OTLP_REMOTE_FIELD: DataSourceField = {
  key: 'otlpRemote',
  label: 'Accept OTLP from other machines',
  type: 'checkbox',
  defaultValue: 'no',
  helpText:
    'Off: only apps on this machine can send OTLP (127.0.0.1:4317/4318). On: the collector ' +
    'listens on every interface with no authentication, so firewall ports 4317 and 4318 to ' +
    'trusted networks.',
};

// Names this source (the obzly_source resource attribute): Web analytics and
// the ingestion status group its logs under this name instead of guessing
// one from the service and host.
export const SOURCE_NAME_FIELD: DataSourceField = {
  key: 'sourceName',
  label: 'Source name (optional)',
  defaultValue: '',
  placeholder: 'e.g. edge-proxy',
  helpText:
    'Set as the obzly_source resource attribute. Web analytics and the ingestion status show this ' +
    'source under this name; without it they identify it by Kubernetes workload, else service and host.',
};

/** The resource processor line that sets obzly_source, or "" without a name. */
export function sourceNameAttributeYaml(fieldValues: Record<string, string>): string {
  const name = (fieldValues.sourceName ?? '').trim();
  if (!name) return '';
  const quoted = JSON.stringify(name);
  return `
      - key: obzly_source
        value: ${quoted}
        action: upsert`;
}

export function otlpReceiverYaml(fieldValues: Record<string, string>): string {
  const host = fieldValues.otlpRemote === 'yes' ? '0.0.0.0' : '127.0.0.1';
  return `  otlp:
    protocols:
      grpc:
        endpoint: ${host}:4317
      http:
        endpoint: ${host}:4318`;
}

// Obzly rejects a whole ingest request over MaxBatchSize (5000 records), and
// the batch processor has no hard cap by default, so busy sources exceeded it.
// A second (200 ms by default) makes fewer, larger batches, which compress better.
// 1000 records: 2500 lines of 3 KB passed its 10 MB limit, and all of them were dropped.
export const BATCH_PROCESSOR_YAML = `  batch:
    timeout: 1s
    send_batch_size: 1000
    send_batch_max_size: 1000`;

// First in every pipeline: refuses data (the sender retries) before the
// collector runs out of memory.
export const MEMORY_LIMITER_PROCESSOR_YAML = `  memory_limiter:
    check_interval: 1s
    limit_mib: 512
    spike_limit_mib: 128`;

// Tested on otelcol-contrib 0.162.0 and 0.166.0.
export function blankLinesFilterYaml(indent = '  '): string {
  return [
    `${indent}# Blank lines (empty or whitespace only) carry nothing, and Obzly refuses`,
    `${indent}# them (MESSAGE_EMPTY): dropped here rather than sent.`,
    `${indent}filter/blank_lines:`,
    `${indent}  error_mode: ignore`,
    `${indent}  logs:`,
    `${indent}    log_record:`,
    `${indent}      - 'log.body == nil or (IsString(log.body) and IsMatch(log.body, "^\\\\s*$"))'`,
  ].join('\n');
}

// Cloud/host resource attributes (cloud.*, host.id, host.name, os.type) that
// Infrastructure uses. Detectors that don't apply are skipped; env first so
// OTEL_RESOURCE_ATTRIBUTES wins, system last as the fallback.
export const RESOURCEDETECTION_PROCESSOR_YAML = `  resource_detection:
    detectors: [env, ec2, gcp, azure, system]
    timeout: 5s
    override: false`;

// Where tailed files' read offsets live, so a restart neither skips nor
// re-sends lines, and in its queue directory the data still to send.
export const FILE_STORAGE_DIR = '/var/lib/otelcol/file_storage';
export const WINDOWS_FILE_STORAGE_DIR = 'C:\\ProgramData\\otelcol-contrib\\file_storage';

/** What the disk queue needs from the machine, for a source's instructions. */
export function diskQueueNote(maxGiB = DEFAULT_DISK_QUEUE_GIB): string {
  return (
    `While Obzly is busy or unreachable, data waits on disk: up to ${maxGiB} GiB each for logs, ` +
    `traces and metrics, so keep that much free. To change the API key, switch the collector to ` +
    `the new key before you delete the old one: data sent with a deleted key is dropped.`
  );
}

export const FILE_STORAGE_NOTE =
  `Read offsets and waiting data are kept in ${FILE_STORAGE_DIR}: create it first, writable by the ` +
  `collector's user (e.g. sudo install -d -o "$USER" ${FILE_STORAGE_DIR}). ${diskQueueNote()}`;

// On Windows the queue's file grows to twice what it holds. A full queue also
// holds up a service stop: the batch processor waits to hand over its last batch.
export const WINDOWS_DISK_QUEUE_NOTE =
  `${diskQueueNote(2 * DEFAULT_DISK_QUEUE_GIB)} If the service hangs in "Stopping", the buffer is full ` +
  `because Obzly is unreachable: it stops once Obzly answers again. Stop-Process -Name otelcol-contrib ` +
  `-Force keeps what is on disk but can lose the last few thousand records.`;

/**
 * The top-level extensions block: health_check always (a long-lived
 * service), file_storage and the disk queue's when the config tails files.
 */
export function extensionsYaml(
  options: { fileStorageDir?: string; healthCheckEndpoint?: string } = {},
): string {
  const dir = options.fileStorageDir;
  const queueDir = dir && `${dir}${dir.includes('\\') ? '\\' : '/'}queue`;
  const storage = dir
    ? `
  file_storage:
    directory: '${dir}'
    create_directory: true
${queueStorageYaml('  ', `'${queueDir}'`)}`
    : '';
  return `extensions:
  health_check:
    endpoint: ${options.healthCheckEndpoint ?? 'localhost:13133'}${storage}`;
}

/** The service.extensions line matching extensionsYaml. */
export function serviceExtensionsYaml(withFileStorage = false): string {
  return `  extensions: [health_check${withFileStorage ? ', file_storage, file_storage/queue' : ''}]`;
}
