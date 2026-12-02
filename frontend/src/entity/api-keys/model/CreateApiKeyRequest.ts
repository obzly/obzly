import type { ApiKeyScope } from './ApiKeyScope';

export interface CreateApiKeyRequest {
  name: string;
  /** Scopes beyond ingest, which every key has. */
  scopes?: ApiKeyScope[];
}
