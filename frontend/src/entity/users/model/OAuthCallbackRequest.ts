export interface OAuthCallbackRequest {
  code: string;
  redirectUri: string;
  // The signed CSRF token from userApi.generateOAuthState.
  state: string;
  // SSO only: the PKCE verifier stored when the sign-in started.
  codeVerifier?: string;
}
