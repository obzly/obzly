import { describe, expect, it } from 'vitest';

import { ApiKeyScope } from '../../../entity/api-keys/model/ApiKeyScope';
import { hasScope, orderedScopes, requestScopes, withScope } from './apiKeyScopes';

describe('apiKeyScopes', () => {
  it('adds or removes one scope and keeps the others and ingest', () => {
    const cloudKey = [ApiKeyScope.INGEST, ApiKeyScope.CLOUD];
    expect(withScope(cloudKey, ApiKeyScope.READ, true)).toEqual([
      ApiKeyScope.INGEST,
      ApiKeyScope.CLOUD,
      ApiKeyScope.READ,
    ]);
    expect(withScope(cloudKey, ApiKeyScope.CLOUD, false)).toEqual([ApiKeyScope.INGEST]);
    expect(withScope(undefined, ApiKeyScope.READ, true)).toEqual([
      ApiKeyScope.INGEST,
      ApiKeyScope.READ,
    ]);
  });

  it('sends only the optional scopes, since ingest is implicit', () => {
    expect(requestScopes([ApiKeyScope.READ, ApiKeyScope.INGEST, ApiKeyScope.CLOUD])).toEqual([
      ApiKeyScope.CLOUD,
      ApiKeyScope.READ,
    ]);
    expect(requestScopes([ApiKeyScope.INGEST])).toEqual([]);
  });

  it('lists ingest first, even for a key listed without scopes', () => {
    expect(orderedScopes([ApiKeyScope.READ, ApiKeyScope.INGEST])).toEqual([
      ApiKeyScope.INGEST,
      ApiKeyScope.READ,
    ]);
    expect(orderedScopes(undefined)).toEqual([ApiKeyScope.INGEST]);
  });

  it('tells whether a key has a scope', () => {
    expect(hasScope({ scopes: [ApiKeyScope.INGEST, ApiKeyScope.READ] }, ApiKeyScope.READ)).toBe(
      true,
    );
    expect(hasScope({ scopes: [ApiKeyScope.INGEST] }, ApiKeyScope.CLOUD)).toBe(false);
  });
});
