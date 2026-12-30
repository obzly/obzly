import { describe, expect, it } from 'vitest';

import { webAclLabels } from './webAclLabels';

const arn = (name: string, region = 'eu-west-1', account = '123456789012', id = '0a1b2c3d-1') =>
  `arn:aws:wafv2:${region}:${account}:regional/webacl/${name}/${id}`;
const cdn = 'arn:aws:wafv2:us-east-1:123456789012:global/webacl/contoso-shop/9f8e7d6c-1';

const labels = (...values: string[]) => [...webAclLabels(values).values()];

describe('webAclLabels', () => {
  it('shows names alone while they differ', () => {
    expect(labels(arn('contoso-shop'), arn('contoso-api'))).toEqual([
      'contoso-shop',
      'contoso-api',
    ]);
  });

  it('adds the region, or CloudFront, only to names that repeat', () => {
    expect(labels(arn('contoso-shop'), cdn, arn('contoso-api'))).toEqual([
      'contoso-shop (eu-west-1)',
      'contoso-shop (CloudFront)',
      'contoso-api',
    ]);
  });

  it('adds the account, then the id, when that is not enough', () => {
    expect(labels(arn('waf'), arn('waf', 'eu-west-1', '210987654321'))).toEqual([
      'waf (eu-west-1, 123456789012)',
      'waf (eu-west-1, 210987654321)',
    ]);
    expect(labels(arn('waf'), arn('waf', 'eu-west-1', '123456789012', 'ffff0000-1'))).toEqual([
      'waf (eu-west-1, 123456789012, 0a1b2c3d)',
      'waf (eu-west-1, 123456789012, ffff0000)',
    ]);
  });

  it('leaves other values as they are', () => {
    expect(labels('0a1b2c3d-classic', 'eu-west-1')).toEqual(['0a1b2c3d-classic', 'eu-west-1']);
  });
});
