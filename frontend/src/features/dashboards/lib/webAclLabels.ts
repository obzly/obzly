// arn:aws:wafv2:eu-west-1:123456789012:regional/webacl/contoso-shop/<id>
const WEB_ACL_ARN = /^arn:[^:]*:wafv2:([^:]*):([^:]*):(regional|global)\/webacl\/([^/]+)\/(.+)$/;

const repeated = (labels: string[]): Set<string> =>
  new Set(labels.filter((label, i) => labels.indexOf(label) !== i));

/**
 * A short label for each value: a web ACL's ARN becomes its name, with the region (or
 * CloudFront), then the account, then its id added only where names repeat. Anything else
 * is its own label.
 */
export function webAclLabels(values: string[]): Map<string, string> {
  const parts = values.map((value) => {
    const match = WEB_ACL_ARN.exec(value);
    if (!match) return [value];
    const [, region, account, scope, name, id] = match;
    return [name, scope === 'global' ? 'CloudFront' : region, account, id.slice(0, 8)];
  });
  const label = (part: string[], details: number) =>
    details === 0 || part.length === 1
      ? part[0]
      : `${part[0]} (${part.slice(1, 1 + details).join(', ')})`;

  let labels = parts.map((part) => label(part, 0));
  for (let details = 1; details <= 3; details++) {
    const same = repeated(labels);
    if (same.size === 0) break;
    labels = labels.map((text, i) => (same.has(text) ? label(parts[i], details) : text));
  }
  return new Map(values.map((value, i) => [value, labels[i]]));
}
