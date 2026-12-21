import type { ApiKeyScope } from './ApiKeyScope';
import type { ApiKeyStatus } from './ApiKeyStatus';

export interface UpdateApiKeyRequest {
  name?: string;
  status?: ApiKeyStatus;
  /** Replaces the key's scopes; ingest always stays. */
  scopes?: ApiKeyScope[];
  /** Step-up code for a status or scope change, required when the user has MFA enabled. */
  mfaCode?: string;
}
