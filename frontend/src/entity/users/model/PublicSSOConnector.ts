import type { SSOProviderType } from './SSOProviderType';

export interface PublicSSOConnector {
  id: string;
  name: string;
  providerType: SSOProviderType;
  buttonLabel: string;
  authorizeUrl: string;
  /** PKCE verifier for authorizeUrl's challenge; kept in this tab and sent back on the callback. */
  codeVerifier?: string;
}
