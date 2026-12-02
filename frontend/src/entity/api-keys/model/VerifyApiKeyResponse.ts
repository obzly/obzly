import type { ApiKeyScope } from './ApiKeyScope';

export interface VerifyApiKeyResponse {
  isValid: boolean;
  apiKeyId?: string;
  scopes?: ApiKeyScope[];
}
