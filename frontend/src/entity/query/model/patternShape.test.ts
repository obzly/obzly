import { describe, expect, it } from 'vitest';

import { isWidePattern } from './patternShape';

describe('isWidePattern', () => {
  it('Test_IsWidePattern_WhenATemplateHasOnlyJsonKeys_IsTrue', () => {
    for (const template of [
      '{\n  "level": "info",\n  "msg":<str>,\n  "user":<str>\n}',
      // As rules saved it before version 4 of the patterns.
      '{\n  "level":<str>,\n  "msg":<str>,\n  "ts":<str>\n}',
      '{\n  "level": 30,\n  "pid": <num>,\n  "tags": [<str>]\n}',
      // Cut at 500 characters in a saved rule.
      '{\n  "level": "info",\n  "msg":<str>,\n  "custo',
    ]) {
      expect(isWidePattern(template), template).toBe(true);
    }
  });

  it('Test_IsWidePattern_WhenATemplateHasTextOfItsOwn_IsFalse', () => {
    for (const template of [
      '{\n  "level": "info",\n  "msg": "user login",\n  "user":<str>\n}',
      '{\n  "method":<str>,\n  "status": 5xx\n}',
      'saved {"user":<str>}',
      '<ip> - - [<ts>] "GET <path>" 2xx',
      '',
    ]) {
      expect(isWidePattern(template), template).toBe(false);
    }
  });
});
