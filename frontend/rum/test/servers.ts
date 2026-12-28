import { readFileSync } from 'node:fs';
import { createServer } from 'node:http';
import type { IncomingHttpHeaders, IncomingMessage, Server, ServerResponse } from 'node:http';
import type { AddressInfo } from 'node:net';

export interface RumEvent {
  t: string;
  at: number;
  vid: string;
  path: string;
  [field: string]: unknown;
}

export interface Batch {
  headers: IncomingHttpHeaders;
  url: string;
  bytes: number;
  body: { v: number; now: number; sid: string; rel?: string; events: RumEvent[] };
}

export interface PageOptions {
  /** Attributes of the script tag (null leaves one out), or false for a page without it. */
  script?: Record<string, string | null> | false;
  /** How often the tag is included. */
  times?: number;
  /** Runs before the browser script. */
  head?: string;
  body?: string;
  headers?: Record<string, string>;
}

export const script = readFileSync(
  new URL('../../dist/rum/v1/obzly-rum.js', import.meta.url),
  'utf8',
);

/** The ?wait= values the APIs follow: a timer never gets a number from a request. */
const WAITS_MS = [200, 400, 1000, 2000, 3000];

const listen = async (handler: (req: IncomingMessage, res: ServerResponse) => Promise<void>) => {
  const server = createServer((req, res) => {
    handler(req, res).catch((error: unknown) => {
      // A request cut off half-way (a page or a test that ends) is no failure; anything else is.
      if (error !== req.errored) throw error;
    });
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
  return { server, origin: `http://127.0.0.1:${(server.address() as AddressInfo).port}` };
};

const readBody = async (req: IncomingMessage) => {
  const chunks: Buffer[] = [];
  for await (const chunk of req) chunks.push(chunk as Buffer);
  return Buffer.concat(chunks);
};

/** The monitored site, two more APIs it calls, and Obzly, each on its own origin. */
export class Servers {
  site = '';
  api = '';
  other = '';
  obzly = '';

  config: { status: number; body: Record<string, unknown>; delayMs: number } = {
    status: 200,
    body: { v: 1, sample: 100, trace: true, traceTo: [], consent: false, remember: true },
    delayMs: 0,
  };
  /** What Obzly answers to data. */
  answer = { status: 204, headers: {} as Record<string, string> };
  configRequests: { url: string; headers: IncomingHttpHeaders }[] = [];
  batches: Batch[] = [];
  /** Requests the page made to its site and the two APIs. */
  calls: { url: string; method: string; headers: IncomingHttpHeaders; body: string }[] = [];
  pages = new Map<string, PageOptions>();

  private servers: Server[] = [];

  async start() {
    const api = await listen((req, res) => this.serveApi(req, res));
    const other = await listen((req, res) => this.serveApi(req, res));
    const obzly = await listen((req, res) => this.serveObzly(req, res));
    const site = await listen((req, res) => this.serveSite(req, res));
    this.servers = [api, other, obzly, site].map(({ server }) => server);
    [this.api, this.other, this.obzly, this.site] = [api, other, obzly, site].map(
      ({ origin }) => origin,
    );
  }

  async stop() {
    for (const server of this.servers) {
      server.closeAllConnections();
      await new Promise((resolve) => server.close(resolve));
    }
  }

  get events(): RumEvent[] {
    return this.batches.flatMap(({ body }) => body.events);
  }

  ofType(type: string): RumEvent[] {
    return this.events.filter(({ t }) => t === type);
  }

  callsTo(path: string) {
    return this.calls.filter(({ url, method }) => method !== 'OPTIONS' && url.startsWith(path));
  }

  private async serveObzly(req: IncomingMessage, res: ServerResponse) {
    const url = req.url ?? '';
    const cors = { 'Access-Control-Allow-Origin': '*' };
    if (url === '/rum/v1/obzly-rum.js') {
      res.writeHead(200, { ...cors, 'Content-Type': 'text/javascript; charset=utf-8' });
      res.end(script);
    } else if (url.includes('/v1/rum/config')) {
      this.configRequests.push({ url, headers: req.headers });
      await new Promise((resolve) => setTimeout(resolve, this.config.delayMs));
      res.writeHead(this.config.status, { ...cors, 'Content-Type': 'application/json' });
      res.end(JSON.stringify(this.config.status === 200 ? this.config.body : {}));
    } else if (req.method === 'POST' && url.includes('/v1/rum?')) {
      const body = await readBody(req);
      this.batches.push({
        headers: req.headers,
        url,
        bytes: body.length,
        body: JSON.parse(body.toString()),
      });
      res.writeHead(this.answer.status, { ...cors, ...this.answer.headers });
      res.end();
    } else {
      // A preflight would land here: the script must never cause one.
      res.writeHead(404);
      res.end();
    }
  }

  private async serveApi(req: IncomingMessage, res: ServerResponse) {
    const body = await readBody(req);
    const url = req.url ?? '';
    this.calls.push({
      url,
      method: req.method ?? '',
      headers: req.headers,
      body: body.toString(),
    });
    const cors = {
      'Access-Control-Allow-Origin': '*',
      'Access-Control-Allow-Headers': 'traceparent, content-type, x-page',
      'Access-Control-Allow-Methods': 'GET, POST, PUT',
    };
    if (req.method === 'OPTIONS') {
      res.writeHead(204, cors);
      res.end();
      return;
    }
    if (url === '/broken.js') {
      // Without the header that lets other sites read it, browsers hide its errors.
      res.writeHead(200, { 'Content-Type': 'text/javascript' });
      res.end('throw new Error("hidden")');
      return;
    }
    const asked = /[?&]wait=(\d+)/.exec(url)?.[1];
    if (asked) {
      const wait = WAITS_MS.find((ms) => String(ms) === asked);
      if (!wait) {
        res.writeHead(400, cors);
        res.end('Add this wait to WAITS_MS');
        return;
      }
      await new Promise((resolve) => setTimeout(resolve, wait));
    }
    const status = Number(/[?&]status=(\d+)/.exec(url)?.[1] ?? 200);
    if (status === 0) {
      res.destroy();
      return;
    }
    res.writeHead(status, { ...cors, 'Content-Type': 'application/json' });
    res.end('{"ok":true}');
  }

  private async serveSite(req: IncomingMessage, res: ServerResponse) {
    const path = (req.url ?? '').split('?')[0];
    const page = this.pages.get(path);
    if (path === '/picture.svg') {
      res.writeHead(200, { 'Content-Type': 'image/svg+xml' });
      res.end(
        // Browsers leave images with few bytes per pixel out of LCP.
        `<svg xmlns="http://www.w3.org/2000/svg" width="600" height="400"><!--${'x'.repeat(20_000)}--><rect width="600" height="400" fill="teal"/></svg>`,
      );
    } else if (path === '/away') {
      res.writeHead(200, { 'Content-Type': 'text/html' });
      res.end('<!doctype html><title>Away</title><p>Away</p>');
    } else if (page) {
      res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', ...page.headers });
      res.end(this.html(page));
    } else {
      await this.serveApi(req, res);
    }
  }

  private html({
    script: attributes = {},
    times = 1,
    head = '',
    body = '<h1>Shop</h1>',
  }: PageOptions) {
    const all = {
      src: `${this.obzly}/rum/v1/obzly-rum.js`,
      crossorigin: 'anonymous',
      'data-site': 'us-east',
      'data-key': 'obz_rum_test',
      ...attributes,
    };
    const tag = `<script async ${Object.entries(all)
      .filter(([, value]) => value !== null)
      .map(([name, value]) => `${name}="${value}"`)
      .join(' ')}></script>`;
    return `<!doctype html><html><head><title>Private title</title>${head}${
      attributes === false ? '' : tag.repeat(times)
    }</head><body>${body}</body></html>`;
  }
}
