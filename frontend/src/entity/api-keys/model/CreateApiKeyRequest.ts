import type { ApiKeyScope } from './ApiKeyScope';

export interface CreateApiKeyRequest {
  name: string;
  /** Scopes beyond ingest, which every key has. */
  scopes?: ApiKeyScope[];
  /** Step-up code, required when the user has MFA enabled. */
  mfaCode?: string;
}
