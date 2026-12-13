import type { AssertionKind } from '../../../entity/synthetics';

export const METHODS = ['GET', 'HEAD', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS'];

export const HTTP_ASSERTIONS: AssertionKind[] = [
  'status',
  'response_time_ms',
  'header',
  'json',
  'body',
];

export const BROWSER_ASSERTIONS: AssertionKind[] = [
  'status',
  'element',
  'text',
  'title',
  'load_time_ms',
  'lcp_ms',
  'cls',
  'page_errors',
];
