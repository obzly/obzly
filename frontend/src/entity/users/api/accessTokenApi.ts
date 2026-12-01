import { getApplicationServer } from '../../../constants';
import RequestOptions from '../../../shared/api/RequestOptions';
import { apiHelper } from '../../../shared/api/apiHelper';
import type {
  AccessToken,
  CreateAccessTokenResponse,
  ListAccessTokensResponse,
  TokenCall,
  TokenScope,
} from '../model/AccessToken';

// Identity routes: always the server's own origin, never a Site.
const baseUrl = () => `${getApplicationServer()}/api/v1/access-tokens`;

export const accessTokenApi = {
  /** writeAvailable is false while the server has MCP write access turned off. */
  async list(): Promise<ListAccessTokensResponse> {
    const response: Partial<ListAccessTokensResponse> & { accessTokens: AccessToken[] } =
      await apiHelper.fetchGetJson(baseUrl(), new RequestOptions());
    return {
      accessTokens: response.accessTokens,
      writeAvailable: !!response.writeAvailable,
      toolsets: response.toolsets ?? [],
      activityDays: response.activityDays ?? 30,
    };
  },

  /**
   * write adds the mcp:write scope (MCP write tools); it needs a session that passed MFA.
   * scope limits the token: sites and projects (empty = all) and toolsets added to core.
   */
  async create(
    name: string,
    expiresInDays: number,
    mfaCode?: string,
    write = false,
    scope?: TokenScope,
  ): Promise<CreateAccessTokenResponse> {
    const requestOptions = new RequestOptions();
    requestOptions.setBody(
      JSON.stringify({ name, expiresInDays, mfaCode: mfaCode || undefined, write, ...scope }),
    );
    return apiHelper.fetchPostJson(baseUrl(), requestOptions);
  },

  /** Replaces a token's sites, projects and toolsets; asks for the MFA code like create. */
  async update(id: string, scope: TokenScope, mfaCode?: string): Promise<AccessToken> {
    const requestOptions = new RequestOptions();
    requestOptions.setBody(JSON.stringify({ ...scope, mfaCode: mfaCode || undefined }));
    return apiHelper.fetchPatchJson(`${baseUrl()}/${id}`, requestOptions);
  },

  /** The newest MCP calls made with a token or connected app (by its id). */
  async activity(id: string): Promise<TokenCall[]> {
    const response: { calls: TokenCall[] } = await apiHelper.fetchGetJson(
      `${baseUrl()}/${id}/activity`,
      new RequestOptions(),
    );
    return response.calls ?? [];
  },

  async revoke(id: string): Promise<void> {
    await apiHelper.fetchDeleteJson(`${baseUrl()}/${id}`, new RequestOptions());
  },
};
