/**
 * Every key has INGEST (send data); CLOUD adds the cloud cost, advice and posture receivers;
 * READ lets it read its own project's metrics and traces (Prometheus and Jaeger APIs).
 */
export enum ApiKeyScope {
  INGEST = 'ingest',
  CLOUD = 'cloud',
  READ = 'read',
}
