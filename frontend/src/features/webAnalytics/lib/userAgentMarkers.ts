// The text by which a Logs search finds a browser's or crawler's requests, as the backend
// tells them apart (backend/internal/util/useragent). A search is case-sensitive.

/**
 * Browsers by the User-Agent parts that name them, weakest first: a later one's part in the
 * same User-Agent wins (Edge also says Chrome and Safari).
 */
const BROWSERS: [name: string, markers: string[]][] = [
  ['Safari', ['Safari', 'AppleWebKit']],
  ['Android Browser', ['Android']],
  ['Chrome', ['Chrome', 'CriOS']],
  ['Firefox', ['Firefox', 'FxiOS']],
  ['IE', ['MSIE', 'Trident']],
  ['Opera', ['OPR', 'Opera', 'OPiOS']],
  ['Opera Mini', ['Mini']],
  ['Edge', ['Edg']],
  ['Vivaldi', ['Vivaldi']],
  ['Samsung Browser', ['SamsungBrowser']],
  ['Amazon Silk', ['Silk']],
  ['Falkon', ['Falkon']],
  ['Nintendo Browser', ['NintendoBrowser']],
  ['Yandex Browser', ['YaBrowser']],
  ['Huawei Browser', ['HuaweiBrowser']],
];

/** Known crawlers, first match wins. Any other's name is itself a part of its User-Agent. */
const CRAWLERS: [name: string, markers: string[]][] = [
  ['Googlebot', ['Googlebot']],
  ['Google Search Console', ['Google-InspectionTool']],
  ['Google AdsBot', ['AdsBot-Google']],
  ['Bingbot', ['bingbot']],
  ['Bing preview', ['BingPreview']],
  ['DuckDuckBot', ['DuckDuckBot']],
  ['DuckAssistBot', ['DuckAssistBot']],
  ['YandexBot', ['YandexBot']],
  ['Baiduspider', ['Baiduspider']],
  ['Applebot', ['Applebot']],
  ['PetalBot', ['PetalBot']],
  ['Yahoo Slurp', ['Slurp']],
  ['Amazonbot', ['Amazonbot']],
  ['GPTBot', ['GPTBot']],
  ['OAI-SearchBot', ['OAI-SearchBot']],
  ['ChatGPT-User', ['ChatGPT-User']],
  ['ClaudeBot', ['ClaudeBot']],
  ['Claude-User', ['Claude-User']],
  ['Claude-SearchBot', ['Claude-SearchBot']],
  ['Claude-Web', ['Claude-Web']],
  ['Anthropic AI', ['anthropic-ai']],
  ['PerplexityBot', ['PerplexityBot']],
  ['Perplexity-User', ['Perplexity-User']],
  ['MistralAI-User', ['MistralAI-User']],
  ['CCBot', ['CCBot']],
  ['Bytespider', ['Bytespider']],
  ['Meta AI', ['meta-external']],
  ['Cohere AI', ['cohere-ai']],
  ['Facebook preview', ['facebookexternalhit']],
  ['Twitterbot', ['Twitterbot']],
  ['LinkedInBot', ['LinkedInBot']],
  ['Slackbot', ['Slackbot']],
  ['Discordbot', ['Discordbot']],
  ['TelegramBot', ['TelegramBot']],
  ['SemrushBot', ['Semrush']],
  ['AhrefsBot', ['Ahrefs']],
  ['MJ12bot', ['MJ12bot']],
  ['DotBot', ['DotBot']],
  ['AWS load balancer health check', ['ELB-HealthChecker']],
  ['Route 53 health check', ['Route53']],
  ['Google Cloud health check', ['GoogleHC']],
  ['Envoy health check', ['Envoy/HC']],
  ['Consul health check', ['Consul Health']],
  ['Kubernetes probe', ['kube-probe']],
  ['Obzly probe', ['obzly-probe']],
  ['Prometheus blackbox', ['Blackbox']],
  ['Prometheus', ['Prometheus']],
  ['Pingdom', ['Pingdom']],
  ['UptimeRobot', ['UptimeRobot']],
  ['StatusCake', ['StatusCake']],
  ['Site24x7', ['Site24x7']],
  ['Headless Chrome', ['HeadlessChrome']],
  ['Lighthouse', ['Lighthouse']],
  ['curl', ['curl/']],
  ['Wget', ['Wget/']],
  ['Python', ['python-', 'Python-', 'aiohttp']],
  ['Go HTTP client', ['Go-http-client']],
  ['HTTP client library', ['HttpClient', 'httpclient']],
  ['Java', ['Java/']],
  ['axios', ['axios/']],
  ['Node.js', ['node-fetch', 'undici']],
  ['Postman', ['Postman']],
  ['Insomnia', ['insomnia/']],
  ['k6', ['k6/']],
  ['ApacheBench', ['ApacheBench']],
];

export const NO_USER_AGENT = 'No user agent';

export interface Markers {
  /** Any of these is in the User-Agent. */
  include: string[];
  /** None of these is. */
  exclude: string[];
}

/** How to find a browser's requests among those of present (busiest first); null for one a search can't tell. */
export const browserMarkers = (name: string, present: string[]): Markers | null => {
  const index = BROWSERS.findIndex(([browser]) => browser === name);
  if (index < 0) return null;
  return {
    include: BROWSERS[index][1],
    exclude: present.flatMap(
      (other) => BROWSERS.slice(index + 1).find(([b]) => b === other)?.[1] ?? [],
    ),
  };
};

/** How to find a crawler's requests among those of present (busiest first); null for one a search can't tell. */
export const crawlerMarkers = (name: string, present: string[]): Markers | null => {
  if (name === 'Other' || name === NO_USER_AGENT) return null;
  const index = CRAWLERS.findIndex(([crawler]) => crawler === name);
  if (index < 0) return { include: [name], exclude: [] };
  return {
    include: CRAWLERS[index][1],
    exclude: present.flatMap(
      (other) => CRAWLERS.slice(0, index).find(([c]) => c === other)?.[1] ?? [],
    ),
  };
};
