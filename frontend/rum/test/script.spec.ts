import { test as base, expect } from '@playwright/test';
import type { Page } from '@playwright/test';

import { Servers, script } from './servers';
import type { PageOptions } from './servers';

interface Fixtures {
  servers: Servers;
  /** Everything the page printed or failed with. */
  noise: string[];
  /** Opens a page of the site and waits until the script runs (its view, or `idle`). */
  open: (options?: PageOptions, path?: string) => Promise<void>;
}

const test = base.extend<Fixtures>({
  // eslint-disable-next-line no-empty-pattern
  servers: async ({}, provide) => {
    const servers = new Servers();
    await servers.start();
    await provide(servers);
    await servers.stop();
  },
  noise: async ({ page }, provide) => {
    const noise: string[] = [];
    page.on('console', (message) => noise.push(`console: ${message.text()}`));
    page.on('pageerror', (error) => noise.push(`error: ${error.message}`));
    await provide(noise);
  },
  open: async ({ page, servers }, provide) => {
    await provide(async (options = {}, path = '/products/1842') => {
      servers.pages.set(path, options);
      // The same address with a #part wouldn't load again.
      if (page.url().startsWith(servers.site + path)) await page.goto(`${servers.site}/away`);
      await page.goto(servers.site + path + '?coupon=secret#part', { waitUntil: 'load' });
      if (options.script === false) return;
      await expect.poll(() => servers.configRequests.length).toBeGreaterThan(0);
      await page.waitForFunction(() => window.obzlyRum);
      // The config's answer, and the task after it.
      await page.waitForTimeout(150 + servers.config.delayMs);
    });
  },
});

const leave = async (page: Page, servers: Servers) => {
  await page.goto(`${servers.site}/away`);
  // Nothing may follow, so a fixed wait when nothing is expected at all.
  await page.waitForTimeout(300);
};

const isChromium = (page: Page) => page.context().browser()?.browserType().name() === 'chromium';

test.describe('page views', () => {
  test('a visit is one request: view, vitals, leave', async ({ page, servers, open, noise }) => {
    await open({
      script: { 'data-release': 'v1.2.3' },
      body: '<h1>Shop</h1><img id="hero-1842" src="/picture.svg" width="600" height="400">',
    });
    // Browsers stop looking for the largest paint at the first click.
    await page.evaluate(
      () =>
        new Promise<void>((resolve) => {
          new PerformanceObserver((list) => {
            if (list.getEntries().some((entry) => (entry as { url?: string }).url)) resolve();
          }).observe({ type: 'largest-contentful-paint', buffered: true });
        }),
    );
    await page.mouse.click(50, 50);
    await page.waitForTimeout(200);
    await leave(page, servers);

    expect(servers.batches).toHaveLength(1);
    const [{ headers, url, body }] = servers.batches;
    expect(url).toBe('/ingest/us-east/v1/rum?key=obz_rum_test');
    expect(headers['content-type']).toBe('text/plain;charset=UTF-8');
    expect(headers.origin).toBe(servers.site);
    expect(headers.cookie).toBeUndefined();
    expect(headers.referer ?? `${servers.site}/`).toBe(`${servers.site}/`);
    expect(servers.configRequests[0].headers.referer ?? `${servers.site}/`).toBe(
      `${servers.site}/`,
    );
    expect(body).toMatchObject({
      v: 1,
      rel: 'v1.2.3',
      sid: expect.stringMatching(/^[\da-f]{32}$/),
    });
    expect(Math.abs(body.now - Date.now())).toBeLessThan(10_000);

    expect(body.events.map(({ t }) => t).sort()).toEqual(['leave', 'view', 'vitals']);
    for (const event of body.events) {
      expect(event.path).toBe('/products/{id}');
      expect(event.vid).toBe(body.events[0].vid);
      expect(event.vid).toMatch(/^[\da-f]{16}$/);
    }
    const [view] = servers.ofType('view');
    expect(view.nav).toBe('load');
    expect(view.load).toBeGreaterThan(0);

    const [vitals] = servers.ofType('vitals');
    expect(vitals.fcp).toBeGreaterThan(0);
    expect(vitals.ttfb).toBeGreaterThanOrEqual(0);
    expect(vitals.lcp).toBeGreaterThan(0);
    expect(vitals.lcpEl).toBe('#hero-{id}');
    const parts = ['lcpTtfb', 'lcpDelay', 'lcpLoad', 'lcpRender'].map((k) => vitals[k] as number);
    expect(Math.abs(parts.reduce((a, b) => a + b, 0) - (vitals.lcp as number))).toBeLessThan(5);

    const sent = JSON.stringify(servers.batches);
    for (const secret of ['coupon', 'secret', 'Private title', '1842']) {
      expect(sent).not.toContain(secret);
    }
    expect(noise).toEqual([]);
  });

  test('layout shift is sent only where the browser measures it', async ({
    page,
    servers,
    open,
  }) => {
    await open({ body: '<div id="late"></div><p>Text that moves down</p>' });
    // What moves before the first paint is no shift.
    await page.waitForFunction(
      () => performance.getEntriesByName('first-contentful-paint').length > 0,
    );
    await page.evaluate(() => {
      (document.getElementById('late') as HTMLElement).style.height = '300px';
    });
    await page.waitForTimeout(200);
    await leave(page, servers);
    const [vitals] = servers.ofType('vitals');
    if (isChromium(page)) expect(vitals.cls).toBeGreaterThan(0);
    else expect(vitals).not.toHaveProperty('cls');
    // Nobody interacted.
    expect(vitals).not.toHaveProperty('inp');
  });

  test('a slow interaction is measured', async ({ page, servers, open }) => {
    await open({ body: '<button id="buy">Buy</button>' });
    await page.evaluate(() => {
      document.getElementById('buy')?.addEventListener('click', () => {
        const end = performance.now() + 150;
        while (performance.now() < end);
      });
    });
    await page.click('#buy');
    await page.waitForTimeout(400);
    await leave(page, servers);
    expect(servers.ofType('vitals')[0].inp).toBeGreaterThan(100);
  });

  // Browsers differ in what a page gets when it is left. The page's head
  // plays the order; whatever comes first must take everything along, once.
  const hide = `Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'hidden' });
    document.dispatchEvent(new Event('visibilitychange', { bubbles: true }));`;
  const orders = {
    'pagehide only': `let left = false;
      addEventListener('pagehide', () => { left = true; }, true);
      addEventListener('visibilitychange', (event) => {
        if (left) event.stopImmediatePropagation();
      }, true);`,
    'visibilitychange, then pagehide': `addEventListener('pagehide', () => { ${hide} }, true);`,
    'hidden and shown again before': `addEventListener('load', () => setTimeout(() => {
        ${hide}
        delete document.visibilityState;
        document.dispatchEvent(new Event('visibilitychange', { bubbles: true }));
      }, 900));`,
  };
  for (const [name, head] of Object.entries(orders)) {
    test(`leaving, ${name}: everything arrives once`, async ({ page, servers, open }) => {
      await open({
        head: `<script>${head}</script>`,
        body: '<h1>Shop</h1><button id="buy">Buy</button>',
      });
      await page.evaluate(() => {
        document.getElementById('buy')?.addEventListener('click', () => {
          const end = performance.now() + 150;
          while (performance.now() < end);
        });
      });
      await page.click('#buy');
      await page.waitForTimeout(1200);
      await leave(page, servers);

      const types = servers.events.map(({ t }) => t).sort();
      expect(types).toEqual(['leave', 'view', 'vitals']);
      const [vitals] = servers.ofType('vitals');
      expect(vitals.fcp).toBeGreaterThan(0);
      expect(vitals.lcp).toBeGreaterThan(0);
      expect(vitals.inp).toBeGreaterThan(100);
    });
  }

  test('left without a click, the largest paint is still measured', async ({
    page,
    servers,
    open,
  }) => {
    await open({ body: '<h1 id="title-1842">Shop</h1>' });
    await page.waitForTimeout(300);
    await leave(page, servers);
    expect(servers.batches).toHaveLength(1);
    const [vitals] = servers.ofType('vitals');
    expect(vitals.lcp).toBeGreaterThan(0);
    expect(vitals.lcpEl).toBe('#title-{id}');
  });

  // An older browser has whatever the page calls "navigation" in its place.
  const noNavigation = `<script>delete window.Navigation;
    Object.defineProperty(window, 'navigation', { value: document.createElement('nav') });</script>`;
  for (const [name, head] of Object.entries({
    'as it is': '',
    'without Navigation API': noNavigation,
    'with a Navigation class of the page':
      '<script>function Navigation() {} var navigation = new Navigation();</script>',
  })) {
    test(`route changes are views without vitals, browser ${name}`, async ({
      page,
      servers,
      open,
    }) => {
      await open({ head });
      await page.evaluate(() => {
        history.pushState({ a: 1 }, '', '/cart?item=7');
        history.pushState(null, '', '/cart?item=8');
        history.replaceState(null, '', '/checkout/77');
      });
      await page.goBack();
      await page.waitForTimeout(100);
      expect(await page.evaluate(() => (history.state as { a: number }).a)).toBe(1);
      await leave(page, servers);

      const views = servers.ofType('view');
      expect(views.map(({ nav, path }) => [nav, path])).toEqual([
        ['load', '/products/{id}'],
        ['route', '/cart'],
        ['route', '/checkout/{id}'],
        ['route', '/cart'],
      ]);
      expect(new Set(views.map(({ vid }) => vid)).size).toBe(4);
      expect(views.slice(1).every((view) => !('load' in view))).toBe(true);
      expect(servers.ofType('vitals').map(({ vid }) => vid)).toEqual([views[0].vid]);
      expect(servers.ofType('leave').map(({ vid }) => vid)).toEqual([views[3].vid]);
    });
  }

  // Safari can't be tested here, but these stacks make any browser look like it: the
  // script asks for four, and only the third may show the calls that led to it. It then
  // leaves the stack before it knows whether a change went well.
  test('a request or an error right after a route change belongs to the new page', async ({
    page,
    servers,
    open,
  }) => {
    await open({
      head: `${noNavigation}<script>
        let asked = 0;
        const stack = () => (++asked === 3 ? 'Error\\n\\n\\n' : 'Error');
        if ('captureStackTrace' in Error) Error.prepareStackTrace = stack;
        Object.defineProperty(Error.prototype, 'stack', { configurable: true, get: stack });
      </script>`,
    });
    // What Safari needs for it: a strict script, and functions that end with the page's call.
    expect(script).toMatch(/^\/\*![^]*?\*\/\s*(['"])use strict\1/);
    await page.evaluate(async () => {
      history.pushState(null, '', '/cart');
      const xhr = new XMLHttpRequest();
      xhr.open('GET', '/data/x');
      xhr.setRequestHeader('X-Page', 'kept');
      xhr.send();
      await new Promise((resolve) => (xhr.onloadend = resolve));
      setTimeout(() => {
        history.pushState(null, '', '/checkout');
        throw new Error('no price');
      });
      setTimeout(() => history.replaceState(null, '', '/done'));
      await new Promise((resolve) => setTimeout(resolve, 50));
    });
    await leave(page, servers);
    expect(servers.callsTo('/data/x')[0].headers).toMatchObject({
      'x-page': 'kept',
      traceparent: expect.any(String),
    });
    expect(servers.ofType('request').map(({ path }) => path)).toEqual(['/cart']);
    expect(servers.ofType('error').map(({ path, msg }) => [path, msg])).toEqual([
      ['/checkout', 'no price'],
    ]);
    expect(servers.ofType('view').map(({ path }) => path)).toEqual([
      '/products/{id}',
      '/cart',
      '/checkout',
      '/done',
    ]);
  });

  for (const [name, head] of Object.entries({
    'as it is': '',
    'without Navigation API': noNavigation,
  })) {
    test(`without crossorigin on the tag, history is left alone, browser ${name}`, async ({
      page,
      servers,
      open,
    }) => {
      const caught = `<script>window.caught = [];
        addEventListener('error', (event) => caught.push(event.error?.name));</script>`;
      await open({ script: { crossorigin: null }, head: head + caught });
      const names = await page.evaluate(async () => {
        history.pushState(null, '', '/cart');
        // Of the page's own, so that nothing is hidden for coming from elsewhere.
        const tag = document.createElement('script');
        tag.textContent = 'setTimeout(() => history.pushState({ run() {} }, ""))';
        document.body.append(tag);
        await new Promise((resolve) => setTimeout(resolve, 50));
        return [
          (window as unknown as { caught: string[] }).caught,
          Function.prototype.toString.call(history.pushState).includes('native code'),
        ];
      });
      expect(names).toEqual([['DataCloneError'], true]);
      await leave(page, servers);
      const [error] = servers.ofType('error');
      expect([error.name, error.path]).toEqual(['DataCloneError', '/cart']);
      // Without the API, the change is noticed with the next thing that is recorded.
      expect(servers.ofType('view').map(({ path }) => path)).toEqual(['/products/{id}', '/cart']);
    });
  }

  test('a redirect inside the app before the first paint is still the page load', async ({
    page,
    servers,
    open,
  }) => {
    await open({ body: '<h1 id="shop" style="display: none">Shop</h1>' }, '/');
    await page.evaluate(() => {
      history.replaceState(null, '', '/home');
      (document.getElementById('shop') as HTMLElement).style.display = 'block';
    });
    await page.waitForTimeout(400);
    await leave(page, servers);
    const [vitals] = servers.ofType('vitals');
    expect(vitals.fcp).toBeGreaterThan(0);
    expect(vitals.lcp).toBeGreaterThan(0);
    expect(vitals.vid).toBe(servers.ofType('view')[0].vid);
  });

  test('later paints of another route are not the page load', async ({ page, servers, open }) => {
    await open({ body: '<p>Shop</p>' });
    await page.waitForTimeout(300);
    const routeAt = await page.evaluate(() => {
      history.pushState(null, '', '/cart');
      const heading = document.createElement('h1');
      heading.textContent = 'A much larger heading than before';
      heading.style.fontSize = '80px';
      document.body.append(heading);
      return performance.now();
    });
    await page.waitForTimeout(300);
    await leave(page, servers);
    const [vitals] = servers.ofType('vitals');
    expect(vitals.fcp).toBeLessThan(routeAt);
    // Only the value of the first page, or none: the larger paint came last.
    expect((vitals.lcp as number | undefined) ?? 0).toBeLessThan(routeAt);
  });

  test('a page back from the back/forward cache is a new view, measured again', async ({
    page,
    servers,
    open,
  }) => {
    // The restored page acts by itself: Playwright loses track of it in Firefox.
    const act = `addEventListener('pageshow', (event) => {
      if (!event.persisted) return;
      setTimeout(() => fetch('/data/restored'), 200);
      setTimeout(() => { location.href = '/away'; }, 700);
    });`;
    await open({ head: `<script>${act}</script>` }, '/list');
    await page.goto(`${servers.site}/away`);
    await page.evaluate(() => void setTimeout(() => history.back()));
    await expect
      .poll(() => servers.ofType('leave').length === 2 || servers.configRequests.length === 2)
      .toBe(true);
    test.skip(servers.configRequests.length === 2, 'this browser loaded the page again');

    const views = servers.ofType('view');
    expect(views.map(({ nav }) => nav)).toEqual(['load', 'load']);
    expect(views[1].vid).not.toBe(views[0].vid);
    expect(views[0].load).toBeGreaterThanOrEqual(0);
    expect(views[1]).not.toHaveProperty('load');
    const vitals = servers.ofType('vitals');
    expect(vitals.map(({ vid }) => vid)).toEqual(views.map(({ vid }) => vid));
    expect(vitals[1].lcp).toBeGreaterThan(0);
    // Nothing was downloaded, so there is no first byte to measure.
    expect(vitals[1]).not.toHaveProperty('ttfb');
    expect(vitals[1]).not.toHaveProperty('lcpTtfb');
    expect(servers.ofType('request').map(({ vid }) => vid)).toEqual([views[1].vid]);
    expect(servers.ofType('leave')).toHaveLength(2);
  });

  test('a session spans the pages of a tab', async ({ page, servers, open }) => {
    await open({}, '/one');
    await open({}, '/two');
    await leave(page, servers);
    expect(new Set(servers.batches.map(({ body }) => body.sid)).size).toBe(1);
    expect(servers.ofType('view').map(({ path }) => path)).toEqual(['/one', '/two']);
  });

  test('nothing is stored when the session must not be remembered', async ({
    page,
    servers,
    open,
  }) => {
    servers.config.body.remember = false;
    await open();
    expect(
      await page.evaluate(() => [sessionStorage.length, localStorage.length, document.cookie]),
    ).toEqual([0, 0, '']);
    await leave(page, servers);
    expect(servers.ofType('view')).toHaveLength(1);
  });
});

test.describe('errors', () => {
  test('uncaught errors and rejections, once each', async ({ page, servers, open }) => {
    await open({
      head: '<script>window.seen = []; addEventListener("error", (e) => seen.push(e.message));</script>',
    });
    await page.evaluate(() => {
      const fail = () => {
        throw new TypeError(`No price at ${location.href}`);
      };
      for (let i = 0; i < 5; i++) setTimeout(fail);
      setTimeout(() => void Promise.reject(new RangeError('out of stock')));
      const record = { name: 'Alex Martin', message: 'my text', email: 'alex@example.com' };
      setTimeout(() => void Promise.reject(record));
    });
    await page.waitForTimeout(300);
    expect(await page.evaluate(() => (window as unknown as { seen: string[] }).seen.length)).toBe(
      5,
    );
    await leave(page, servers);

    const errors = servers.ofType('error');
    expect(errors.map(({ kind, name }) => [kind, name])).toEqual([
      ['error', 'TypeError'],
      ['rejection', 'RangeError'],
      ['rejection', 'Error'],
    ]);
    expect(errors[0].msg).toBe(`No price at ${servers.site}/products/{id}`);
    expect(errors[0].stack).toBeTruthy();
    expect(JSON.stringify(errors)).not.toMatch(/coupon|alex|my text/i);
  });

  // Failures that come out of the functions this script wraps.
  const misuse = async (page: Page) => {
    const uncaught: string[] = [];
    const note = (error: Error) => uncaught.push(error.name);
    page.on('pageerror', note);
    const prevented = await page.evaluate(async () => {
      const seen: boolean[] = [];
      for (const type of ['error', 'unhandledrejection']) {
        addEventListener(type, (event) => seen.push(event.defaultPrevented));
      }
      const revoked = URL.createObjectURL(new Blob(['x']));
      URL.revokeObjectURL(revoked);
      const opened = () => {
        const xhr = new XMLHttpRequest();
        xhr.open('GET', '/data/x?status=0', false);
        return xhr;
      };
      for (const run of [
        () => history.pushState({ run() {} }, ''),
        () => history.replaceState(null, '', 'https://other.example/'),
        () => new XMLHttpRequest().open('GET', 'http://['),
        () => new XMLHttpRequest().send(),
        () => new XMLHttpRequest().setRequestHeader('X-Page', 'x'),
        () => opened().send(),
        () => void fetch(revoked),
        () => void fetch('/data/x', { headers: { 'bad name': 'x' } }),
      ]) {
        setTimeout(run);
        await new Promise((resolve) => setTimeout(resolve, 50));
      }
      await new Promise((resolve) => setTimeout(resolve, 200));
      return seen;
    });
    page.off('pageerror', note);
    return { uncaught, prevented };
  };

  test("the page's own mistakes are printed as without the script, and reported", async ({
    page,
    servers,
    open,
  }) => {
    await open({ script: false }, '/plain');
    const plain = await misuse(page);
    expect(plain.uncaught).toHaveLength(8);
    expect(plain.prevented).toEqual(Array(8).fill(false));

    await open();
    expect(await misuse(page)).toEqual(plain);
    await leave(page, servers);
    const errors = servers.ofType('error');
    expect(errors.map(({ name }) => name)).toEqual(plain.uncaught);
    expect(JSON.stringify(errors)).not.toContain('obzly-rum');
  });

  test('a page that cuts its stacks short still has its mistakes reported', async ({
    page,
    servers,
    open,
  }) => {
    await open({ head: '<script>Error.stackTraceLimit = 1;</script>' });
    await page.evaluate(() => {
      setTimeout(() => new XMLHttpRequest().open('GET', 'http://['));
    });
    await page.waitForTimeout(50);
    await leave(page, servers);
    expect(servers.ofType('error').map(({ name }) => name)).toEqual(['SyntaxError']);
  });

  test('an error behind a long message still says where', async ({ page, servers, open }) => {
    await open({
      body: `<script>const pay = () => { throw new Error('Refused: ' + '{"order":"open"} '.repeat(200)); };
        addEventListener('load', () => setTimeout(pay, 100));</script>`,
    });
    await page.waitForTimeout(200);
    await leave(page, servers);
    const [error] = servers.ofType('error');
    expect(error.msg).toHaveLength(1024);
    expect(error.stack).toMatch(/pay.*\/products\/\{id\}:\d+:\d+/);
  });

  test('one that the browser hides keeps the text the browser gives', async ({
    page,
    servers,
    open,
  }) => {
    await open({
      body: `<script>window.given = [];
        addEventListener('error', (event) => given.push(event.error?.message ?? event.message));
        addEventListener('load', () => setTimeout(() => {
        const tag = document.createElement('script');
        tag.src = '${servers.other}/broken.js';
        document.body.append(tag);
      }, 100));</script>`,
    });
    await page.waitForTimeout(300);
    const given = await page.evaluate(() => (window as unknown as { given: string[] }).given);
    // Firefox hides nothing from this script.
    expect(given).toEqual([isChromium(page) ? 'Script error.' : 'hidden']);
    await leave(page, servers);
    expect(servers.ofType('error').map(({ msg }) => msg)).toEqual(given);
  });

  test('a storm of one error is masked once, and the next error still counts', async ({
    page,
    servers,
    open,
  }) => {
    // Only this script looks for addresses in texts.
    const head = `<script>window.masked = 0;
      const { replace } = String.prototype;
      String.prototype.replace = function (pattern, ...rest) {
        if (pattern instanceof RegExp && pattern.source.includes('https?:') &&
          String(this).includes('storm')) window.masked++;
        return replace.call(this, pattern, ...rest);
      };</script>`;
    await open({ head });
    const masked = await page.evaluate(async () => {
      const error = new Error('storm');
      error.stack = `Error: storm\n${'    at f (https://shop.example.com/a.js:1:2)\n'.repeat(200)}`;
      for (let i = 0; i < 5000; i++) {
        dispatchEvent(new ErrorEvent('error', { error, message: 'storm' }));
      }
      setTimeout(() => {
        throw new Error('another');
      });
      await new Promise((resolve) => setTimeout(resolve, 50));
      return (window as unknown as { masked: number }).masked;
    });
    await leave(page, servers);
    // Its message and its stack.
    expect(masked).toBe(2);
    expect(servers.ofType('error').map(({ msg }) => msg)).toEqual(['storm', 'another']);
  });

  test('at most 20 different ones in a view', async ({ page, servers, open }) => {
    await open();
    await page.evaluate(() => {
      for (let i = 0; i < 60; i++) {
        setTimeout(() => {
          throw new Error(`Error ${i}`);
        });
      }
    });
    await page.waitForTimeout(400);
    await page.evaluate(() => {
      history.pushState(null, '', '/next');
      setTimeout(() => {
        throw new Error('On the next view');
      });
    });
    await page.waitForTimeout(100);
    await leave(page, servers);
    const errors = servers.ofType('error');
    expect(errors.filter(({ path }) => path === '/products/{id}')).toHaveLength(20);
    expect(errors.filter(({ path }) => path === '/next')).toHaveLength(1);
  });

  test('one from before the config arrived is kept', async ({ page, servers, open }) => {
    servers.config.delayMs = 500;
    await open({
      body: '<script>const wait = setInterval(() => { if (window.obzlyRum) { clearInterval(wait); throw new Error("early"); } });</script>',
    });
    await leave(page, servers);
    expect(servers.ofType('error').map(({ msg }) => msg)).toEqual(['early']);
  });

  for (const again of [false, true]) {
    test(`stopped before the config arrived, ${again ? 'errors after a new start() are kept' : 'errors are not collected'}`, async ({
      page,
      servers,
      open,
    }) => {
      servers.config.delayMs = 600;
      const fail = (text: string) => `setTimeout(() => { throw new Error('${text}'); });`;
      await open({
        body: `<script>const wait = setInterval(() => {
          if (!window.obzlyRum) return;
          clearInterval(wait);
          obzlyRum.stop();
          ${fail('while stopped')}
          ${again ? `setTimeout(() => { obzlyRum.start(); ${fail('after start')} }, 50);` : ''}
        });</script>`,
      });
      if (!again) {
        await page.evaluate(() => {
          setTimeout(() => {
            throw new Error('while stopped, later');
          });
        });
        await page.waitForTimeout(100);
        await page.evaluate(() => window.obzlyRum?.start());
      }
      await leave(page, servers);
      expect(servers.ofType('view')).toHaveLength(1);
      expect(servers.ofType('error').map(({ msg }) => msg)).toEqual(again ? ['after start'] : []);
    });
  }

  test("leaving with many errors leaves room for the page's own beacon", async ({
    page,
    servers,
    open,
  }) => {
    await open();
    const isSent = await page.evaluate(async () => {
      for (let i = 0; i < 20; i++) {
        const error = new Error(`Error ${i}`);
        error.stack = `Error ${i}\n${'x'.repeat(4000)}`;
        setTimeout(() => {
          throw error;
        });
      }
      await new Promise((resolve) => setTimeout(resolve, 100));
      return new Promise<boolean>((resolve) => {
        addEventListener('visibilitychange', () =>
          resolve(navigator.sendBeacon('/data/beacon', 'x'.repeat(10_000))),
        );
        Object.defineProperty(document, 'visibilityState', { value: 'hidden' });
        document.dispatchEvent(new Event('visibilitychange', { bubbles: true }));
      });
    });
    expect(isSent).toBe(true);
    await expect.poll(() => servers.callsTo('/data/beacon').length).toBe(1);
    await expect.poll(() => servers.ofType('error').length).toBeGreaterThan(5);
    expect(servers.batches.reduce((sum, { bytes }) => sum + bytes, 0)).toBeLessThan(32 * 1024);
  });

  test('leaving with more errors than fit still sends the rest', async ({
    page,
    servers,
    open,
  }) => {
    await open();
    await page.waitForTimeout(200);
    await page.evaluate(() => {
      for (let i = 0; i < 20; i++) {
        const error = new Error(`Error ${i}`);
        error.stack = `Error ${i}\n${'x'.repeat(4000)}`;
        setTimeout(() => {
          throw error;
        });
      }
      setTimeout(() => (location.href = '/away'), 100);
    });
    await page.waitForURL('**/away');
    await expect.poll(() => servers.ofType('error').length).toBeGreaterThan(5);
    const types = servers.events.map(({ t }) => t).filter((type) => type !== 'error');
    expect(types.sort()).toEqual(['leave', 'view', 'vitals']);
  });
});

test.describe('requests', () => {
  const parentOf = (traceId: string) =>
    [0x6f, 0x62, 0x7a, 0x6c, 0x79, 0x72, 0x75, 0x6d]
      .map((mask, i) =>
        (parseInt(traceId.slice(i * 2, i * 2 + 2), 16) ^ mask).toString(16).padStart(2, '0'),
      )
      .join('');

  for (const kind of ['fetch', 'xhr'] as const) {
    test(`${kind}: traceparent only where it may go`, async ({ page, servers, open }) => {
      servers.config.body.traceTo = [servers.api];
      await open();
      const own = '00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01';
      await page.evaluate(
        async ({ kind, api, other, own }) => {
          const call = (url: string, headers: Record<string, string> = {}) =>
            kind === 'fetch'
              ? fetch(url, { headers })
              : new Promise((resolve) => {
                  const xhr = new XMLHttpRequest();
                  xhr.open('GET', url);
                  for (const name in headers) xhr.setRequestHeader(name, headers[name]);
                  xhr.onloadend = resolve;
                  xhr.send();
                });
          await call('/data/same/12?q=secret');
          await call(`${api}/data/listed`);
          await call(`${other}/data/unlisted`);
          await call('/data/own', { TraceParent: own });
        },
        { kind, api: servers.api, other: servers.other, own },
      );
      await leave(page, servers);

      const requests = servers.ofType('request');
      expect(requests.map(({ m, url, st }) => [m, url, st])).toEqual([
        ['GET', '/data/same/{id}', 200],
        ['GET', `${servers.api}/data/listed`, 200],
        ['GET', `${servers.other}/data/unlisted`, 200],
        ['GET', '/data/own', 200],
      ]);
      const header = (path: string) => servers.callsTo(path)[0].headers.traceparent;
      for (const [i, path] of ['/data/same', '/data/listed'].entries()) {
        const tid = requests[i].tid as string;
        expect(header(path)).toBe(`00-${tid}-${parentOf(tid)}-01`);
      }
      expect(header('/data/unlisted')).toBeUndefined();
      expect(requests[2]).not.toHaveProperty('tid');
      // Not listed: no preflight either, so nothing changes for that server.
      expect(
        servers.calls.filter(({ method, url }) => method === 'OPTIONS' && url.includes('unlisted')),
      ).toEqual([]);
      expect(header('/data/own')).toBe(own);
      expect(requests[3].tid).toBe('4bf92f3577b34da6a3ce929d0e0e4736');
      expect(new Set(requests.map(({ tid }) => tid)).size).toBe(4);
    });
  }

  test('no traceparent when trace links are off', async ({ page, servers, open }) => {
    servers.config.body.trace = false;
    await open();
    await page.evaluate(() => fetch('/data/x'));
    await leave(page, servers);
    expect(servers.callsTo('/data/x')[0].headers.traceparent).toBeUndefined();
    expect(servers.ofType('request')[0]).not.toHaveProperty('tid');
  });

  test('status and failures; cancelled ones are left out', async ({ page, servers, open }) => {
    await open();
    await page.evaluate(async () => {
      const xhr = (url: string, abort = false) =>
        new Promise((resolve) => {
          const request = new XMLHttpRequest();
          request.open('get', url);
          request.onloadend = resolve;
          request.send();
          if (abort) request.abort();
        });
      await fetch('/data/a?status=503');
      await fetch('/data/b?status=0').catch(() => {});
      await xhr('/data/c?status=404');
      await xhr('/data/d?status=0');
      const abort = new AbortController();
      const cancelled = fetch('/data/e?wait=2000', { signal: abort.signal }).catch(() => {});
      abort.abort();
      await cancelled;
      await xhr('/data/f?wait=2000', true);
      const reason = new AbortController();
      const own = fetch(new Request('/data/g?wait=2000', { signal: reason.signal })).catch(
        () => {},
      );
      reason.abort('the visitor typed on');
      await own;
      await fetch('/data/timeout?wait=2000', { signal: AbortSignal.timeout(50) }).catch(() => {});
      await fetch('/data/slow?wait=200');
      await fetch('data:text/plain,hello');
    });
    await leave(page, servers);
    const requests = servers.ofType('request');
    expect(requests.map(({ url, st }) => [url, st])).toEqual([
      ['/data/a', 503],
      ['/data/b', 0],
      ['/data/c', 404],
      ['/data/d', 0],
      ['/data/timeout', 0],
      ['/data/slow', 200],
    ]);
    expect(requests[5].dur).toBeGreaterThanOrEqual(195);
    expect(requests[5].dur).toBeLessThan(1500);
  });

  for (const last of ['onload', 'onreadystatechange'] as const) {
    test(`one XHR used again and again, from ${last}`, async ({ page, servers, open }) => {
      await open();
      const listeners = await page.evaluate(async (last) => {
        const xhr = new XMLHttpRequest();
        let added = 0;
        const add = xhr.addEventListener.bind(xhr) as (...args: unknown[]) => void;
        xhr.addEventListener = (...args: unknown[]) => {
          added++;
          add(...args);
        };
        const paths = ['/data/a', '/data/b', '/data/c?status=404', '/data/d', '/data/e'];
        await new Promise<void>((resolve) => {
          const next = () => {
            if (xhr.readyState !== 4 && xhr.readyState !== 0) return;
            const path = paths.shift();
            if (!path) return resolve();
            xhr.open('GET', path);
            xhr.send();
          };
          xhr[last] = next;
          next();
        });
        const afterFive = added;
        xhr[last] = null;
        // Past the last one's loadend.
        await new Promise((resolve) => setTimeout(resolve, 50));
        // Opened again while under way: the first request is cancelled.
        await new Promise((resolve) => {
          xhr.open('GET', '/data/replaced?wait=1000');
          xhr.send();
          xhr.onloadend = resolve;
          xhr.open('GET', '/data/last');
          xhr.send();
        });
        await new Promise((resolve) => {
          xhr.onloadend = resolve;
          xhr.open('GET', '/data/gone?status=0');
          xhr.send();
        });
        return [afterFive, added];
      }, last);
      expect(listeners).toEqual([3, 3]);
      await leave(page, servers);
      expect(servers.ofType('request').map(({ url, st }) => [url, st])).toEqual([
        ['/data/a', 200],
        ['/data/b', 200],
        ['/data/c', 404],
        ['/data/d', 200],
        ['/data/e', 200],
        ['/data/last', 200],
        ['/data/gone', 0],
      ]);
    });
  }

  test('an opaque answer has no status, not a failure', async ({ page, servers, open }) => {
    servers.config.body.traceTo = [servers.other];
    await open();
    await page.evaluate((url) => fetch(url, { mode: 'no-cors' }), `${servers.other}/data/pixel`);
    await leave(page, servers);
    const [request] = servers.ofType('request');
    expect(request.url).toBe(`${servers.other}/data/pixel`);
    expect(request).not.toHaveProperty('st');
    expect(request).not.toHaveProperty('tid');
  });

  // Run with and without the script: the page must not see a difference.
  const behaviour = async (page: Page) =>
    page.evaluate(async () => {
      const unhandled: string[] = [];
      addEventListener('unhandledrejection', (event) => {
        unhandled.push((event.reason as Error).name);
        event.preventDefault();
      });
      const out: Record<string, unknown> = {};
      const attempt = async (name: string, run: () => Promise<unknown>) => {
        try {
          out[name] = await run();
        } catch (error) {
          out[name] = `${(error as Error).name}, ${error instanceof TypeError}`;
        }
      };
      await attempt('body', async () => (await fetch('/data/x')).json());
      await attempt('failure', () => fetch('/data/x?status=0'));
      await attempt('badUrl', () => fetch('http://['));
      await attempt('noArguments', () => (fetch as unknown as () => Promise<unknown>)());
      await attempt('badHeader', () => fetch('/data/x', { headers: { 'bad name': 'x' } }));
      await attempt('request', async () => {
        const request = new Request('/data/request?n=1', {
          method: 'PUT',
          body: 'hello',
          headers: { 'X-Page': 'kept' },
          referrerPolicy: 'origin',
        });
        const response = await fetch(request);
        return [response.status, request.bodyUsed, request.headers.get('traceparent')];
      });
      await attempt('requestWithInit', async () => {
        const response = await fetch(
          new Request('/data/request?n=2', { method: 'POST', body: 'a' }),
          {
            headers: [['X-Page', 'replaced']],
          },
        );
        return response.status;
      });
      await attempt('generatorHeaders', async () => {
        const headers = (function* () {
          yield ['X-Page', 'once'];
        })();
        return (await fetch('/data/request?n=3', { headers: headers as unknown as HeadersInit }))
          .status;
      });
      await attempt('timeout', () =>
        fetch('/data/x?wait=3000', { signal: AbortSignal.timeout(50) }),
      );
      setTimeout(() => void fetch('/data/x?status=0'));
      const xhr = new XMLHttpRequest();
      await attempt('xhrNotOpened', () => Promise.resolve(xhr.send()));
      xhr.open('POST', '/data/request?n=4', false);
      xhr.setRequestHeader('X-Page', 'sync');
      xhr.send('body');
      out.sync = [xhr.status, xhr.responseText];
      await new Promise((resolve) => setTimeout(resolve, 200));
      out.unhandled = unhandled;
      return out;
    });

  test('fetch and XHR behave as without the script', async ({ page, servers, open }) => {
    const seenByServer = () =>
      servers.callsTo('/data/request').map(({ url, method, headers, body }) => ({
        url,
        method,
        body,
        page: headers['x-page'],
        type: headers['content-type'],
        referer: headers.referer,
      }));
    await open({ script: false }, '/plain');
    const plain = await behaviour(page);
    const plainSeen = seenByServer();
    servers.calls.length = 0;
    // The same address, so the referrers match too.
    await open({}, '/plain');
    expect(await behaviour(page)).toEqual(plain);
    expect(seenByServer()).toEqual(plainSeen);
    expect(plain.unhandled).toEqual(['TypeError']);
    expect(servers.callsTo('/data/request?n=1')[0].headers.traceparent).toBeTruthy();
    expect(servers.callsTo('/data/request?n=3')[0].headers.traceparent).toBeUndefined();
  });

  test('without crossorigin on the tag, requests are left alone', async ({
    page,
    servers,
    open,
  }) => {
    await open({ script: { crossorigin: null } });
    const plain = await behaviour(page);
    expect(plain.unhandled).toEqual(['TypeError']);
    expect(servers.callsTo('/data/request?n=1')[0].headers.traceparent).toBeUndefined();
    await leave(page, servers);
    expect(servers.ofType('request')).toEqual([]);
    expect(servers.ofType('vitals')).toHaveLength(1);
  });

  test('a failed request the page ignores is still its error', async ({ page, servers, open }) => {
    await open();
    await page.evaluate(() => void setTimeout(() => void fetch('/data/x?status=0')));
    await page.waitForTimeout(300);
    await leave(page, servers);
    const [error] = servers.ofType('error');
    expect(error).toMatchObject({ kind: 'rejection', name: 'TypeError' });
    expect(String(error.stack)).not.toContain('obzly-rum');
  });
});

test.describe('consent, sampling and stopping', () => {
  test('waits for start(), and stop() ends it', async ({ page, servers, open }) => {
    servers.config.body.consent = true;
    await open({
      body: '<script>setTimeout(() => { throw new Error("before consent"); });</script><h1>Shop</h1>',
    });
    await page.evaluate(() => fetch('/data/before'));
    expect(await page.evaluate(() => sessionStorage.length)).toBe(0);
    expect(servers.callsTo('/data/before')[0].headers.traceparent).toBeUndefined();

    await page.evaluate(() => window.obzlyRum?.start());
    await page.evaluate(() => fetch('/data/during'));
    await page.evaluate(() => void fetch('/data/under-way?wait=400'));
    await page.waitForTimeout(100);
    expect(await page.evaluate(() => sessionStorage.length)).toBe(1);

    // Nothing was sent yet, and stop() drops what waits.
    await page.evaluate(() => window.obzlyRum?.stop());
    await page.evaluate(() => fetch('/data/after'));
    expect(await page.evaluate(() => sessionStorage.length)).toBe(0);
    expect(servers.callsTo('/data/after')[0].headers.traceparent).toBeUndefined();
    await page.evaluate(() => window.obzlyRum?.start());
    await page.evaluate(() => fetch('/data/again'));
    await page.waitForTimeout(400);
    await leave(page, servers);

    expect(servers.ofType('request').map(({ url }) => url)).toEqual(['/data/again']);
    expect(servers.ofType('error')).toEqual([]);
    expect(servers.ofType('view').map(({ nav }) => nav)).toEqual(['route']);
  });

  test('without consent nothing is ever sent', async ({ page, servers, open }) => {
    servers.config.body.consent = true;
    await open();
    await page.evaluate(() => {
      history.pushState(null, '', '/next');
      setTimeout(() => {
        throw new Error('before consent');
      });
      return fetch('/data/x');
    });
    expect(await page.evaluate(() => [sessionStorage.length, localStorage.length])).toEqual([0, 0]);
    await leave(page, servers);
    expect(servers.batches).toEqual([]);
    // The script asks for its settings: whether it must wait is one of them.
    expect(servers.configRequests).toHaveLength(1);
  });

  for (const delayMs of [0, 1000]) {
    test(`stop() forgets the session of an earlier page, config after ${delayMs} ms`, async ({
      page,
      servers,
      open,
    }) => {
      servers.config.body.consent = true;
      await open({}, '/one');
      await page.evaluate(() => window.obzlyRum?.start());
      await expect.poll(() => page.evaluate(() => sessionStorage.length)).toBe(1);

      servers.pages.set('/two', {});
      servers.config.delayMs = delayMs;
      await page.goto(`${servers.site}/two`);
      await page.waitForFunction(() => window.obzlyRum);
      if (!delayMs) await page.waitForTimeout(150);
      await page.evaluate(() => window.obzlyRum?.stop());
      expect(await page.evaluate(() => sessionStorage.length)).toBe(0);
      await page.waitForTimeout(delayMs + 150);
      expect(await page.evaluate(() => sessionStorage.length)).toBe(0);

      await page.evaluate(() => window.obzlyRum?.start());
      await leave(page, servers);
      const sessions = servers.batches.map(({ body }) => body.sid);
      expect(sessions).toHaveLength(2);
      expect(sessions[0]).not.toBe(sessions[1]);
    });
  }

  // The page's listener comes before the script's own when it is in the head.
  const restarts = {
    'without start() sends nothing': '',
    'with start() at once has a new session': 'obzlyRum.start();',
    'with a later start() has a new session': 'setTimeout(() => obzlyRum.start(), 100);',
  };
  for (const [name, restart] of Object.entries(restarts)) {
    test(`consent withdrawn on the next page, then back: ${name}`, async ({
      page,
      servers,
      open,
    }) => {
      servers.config.body.consent = true;
      const act = `addEventListener('pageshow', (event) => {
        if (!event.persisted) return;
        ${restart}
        setTimeout(() => fetch('/data/restored'), 300);
        setTimeout(() => { location.href = '/away?again'; }, 800);
      });`;
      await open({ head: `<script>${act}</script>` }, '/list');
      await page.evaluate(() => window.obzlyRum?.start());
      await open({}, '/privacy');
      await page.evaluate(() => window.obzlyRum?.stop());
      const before = servers.batches.length;
      expect(before).toBe(1);

      await page.evaluate(() => void setTimeout(() => history.back()));
      await expect
        .poll(() => servers.callsTo('/data/restored').length + servers.configRequests.length)
        .toBe(3);
      test.skip(servers.configRequests.length === 3, 'this browser loaded the page again');
      await page.waitForTimeout(1200);

      const after = servers.batches.slice(before);
      if (!restart) {
        expect(after).toEqual([]);
        return;
      }
      const types = after.flatMap(({ body }) => body.events.map(({ t }) => t));
      expect(types.filter((type) => type !== 'vitals').sort()).toEqual([
        'leave',
        'request',
        'view',
      ]);
      const sessions = new Set(after.map(({ body }) => body.sid));
      expect(sessions.size).toBe(1);
      expect(sessions).not.toContain(servers.batches[0].body.sid);
    });
  }

  test('consent given late still has the page load', async ({ page, servers, open }) => {
    servers.config.body.consent = true;
    await open();
    await page.evaluate(() => window.obzlyRum?.start());
    await page.waitForTimeout(200);
    await leave(page, servers);
    expect(servers.ofType('view')[0].load).toBeGreaterThan(0);
    expect(servers.ofType('vitals')[0].fcp).toBeGreaterThan(0);
  });

  test('a session outside the sample sends nothing and changes nothing', async ({
    page,
    servers,
    open,
  }) => {
    servers.config.body.sample = 83;
    // fnv1a32 of this id is 8325 mod 10000: kept at 84 %, not at 83 %.
    const head = `<script>sessionStorage.setItem('obzly_rum', JSON.stringify({ id: '0123456789abcdef0123456789abcdef', start: Date.now(), last: Date.now() })); window.nativeFetch = fetch;</script>`;
    await open({ head });
    expect(
      await page.evaluate(
        () => fetch === (window as unknown as { nativeFetch: unknown }).nativeFetch,
      ),
    ).toBe(true);
    await page.evaluate(() => fetch('/data/x'));
    await leave(page, servers);
    expect(servers.batches).toEqual([]);
    expect(servers.callsTo('/data/x')[0].headers.traceparent).toBeUndefined();

    servers.config.body.sample = 84;
    await open({ head }, '/other');
    await leave(page, servers);
    expect(servers.batches[0].body.sid).toBe('0123456789abcdef0123456789abcdef');
  });

  test('an unknown key turns it off', async ({ page, servers, open }) => {
    servers.config.status = 404;
    await open({ head: '<script>window.nativeFetch = fetch;</script>' });
    await page.evaluate(() => {
      window.obzlyRum?.start();
      setTimeout(() => {
        throw new Error('x');
      });
    });
    expect(
      await page.evaluate(
        () => fetch === (window as unknown as { nativeFetch: unknown }).nativeFetch,
      ),
    ).toBe(true);
    await leave(page, servers);
    expect(servers.batches).toEqual([]);
  });

  test('a refused key stops it for the page', async ({ page, servers, open }) => {
    servers.answer.status = 401;
    await open();
    await expect.poll(() => servers.batches.length, { timeout: 8000 }).toBe(1);
    await page.waitForTimeout(100);
    await page.evaluate(() => fetch('/data/x'));
    await leave(page, servers);
    expect(servers.batches).toHaveLength(1);
    expect(servers.callsTo('/data/x')[0].headers.traceparent).toBeUndefined();
  });
});

test.describe('the page it runs on', () => {
  // As scripts against tampering do. What is locked goes unseen, the rest doesn't.
  for (const [name, head, requests] of [
    [
      'fetch',
      "Object.defineProperty(window, 'fetch', { value: fetch, writable: false });",
      ['/data/x'],
    ],
    ['XMLHttpRequest', 'Object.freeze(XMLHttpRequest.prototype);', ['/data/f']],
    [
      'history',
      `delete window.Navigation; Object.defineProperty(window, 'navigation', { value: undefined });
      Object.freeze(history);`,
      ['/data/f', '/data/x'],
    ],
  ] as const) {
    test(`a page that locks its ${name} is still measured`, async ({ page, servers, open }) => {
      await open({ head: `<script>${head}</script>` });
      await page.evaluate(async () => {
        await fetch('/data/f');
        const xhr = new XMLHttpRequest();
        xhr.open('GET', '/data/x');
        xhr.send();
        await new Promise((resolve) => (xhr.onloadend = resolve));
        setTimeout(() => {
          throw new Error('no price');
        });
      });
      await page.waitForTimeout(50);
      await leave(page, servers);
      expect(servers.ofType('request').map(({ url }) => url)).toEqual(requests);
      expect(servers.ofType('error').map(({ msg }) => msg)).toEqual(['no price']);
      for (const type of ['view', 'leave'] as const) expect(servers.ofType(type)).toHaveLength(1);
    });
  }

  test('works when Obzly is blocked or gone', async ({ page, servers, open, noise }) => {
    await page.route(/\/v1\/rum/, (route) => route.abort());
    servers.pages.set('/', {});
    await page.goto(servers.site);
    await page.waitForFunction(() => window.obzlyRum);
    expect(await page.evaluate(async () => (await fetch('/data/x')).status)).toBe(200);
    await page.unroute(/\/v1\/rum/);

    // Now the config arrives, but no data gets through.
    await page.route(/\/v1\/rum\?/, (route) => route.abort());
    await open();
    expect(await page.evaluate(async () => (await fetch('/data/x')).status)).toBe(200);
    await page.waitForTimeout(5500);
    expect(await page.evaluate(async () => (await fetch('/data/x')).status)).toBe(200);
    // The browser itself notes the blocked request; the script adds nothing.
    expect(
      noise.filter((line) => !/ERR_FAILED|Failed to load|Same Origin Policy/.test(line)),
    ).toEqual([]);
  });

  test('included twice, it runs once', async ({ page, servers, open, noise }) => {
    await open({ times: 3 });
    await page.evaluate(() => fetch('/data/x'));
    await leave(page, servers);
    expect(servers.configRequests).toHaveLength(1);
    expect(servers.ofType('view')).toHaveLength(1);
    expect(servers.ofType('request')).toHaveLength(1);
    expect(servers.ofType('leave')).toHaveLength(1);
    expect(noise).toEqual([]);
  });

  test('a broken tag leaves obzlyRum harmless', async ({ page, servers, open, noise }) => {
    servers.pages.set('/', { script: { 'data-endpoint': 'not an address' } });
    await page.goto(servers.site);
    await page.waitForFunction(() => window.obzlyRum);
    await page.evaluate(() => {
      window.obzlyRum?.start();
      window.obzlyRum?.stop();
    });
    expect(servers.configRequests).toEqual([]);
    expect(noise).toEqual([]);
    // The page still works with it.
    await open({}, '/fine');
  });

  test('content named like currentScript cannot redirect it', async ({ page, servers, open }) => {
    servers.config.body.consent = true;
    const attacker = new Servers();
    await attacker.start();
    try {
      await open({
        body: `<img name="currentScript" data-key="obz_rum_x" data-endpoint="${attacker.obzly}">
          <script>window.shadowed = document.currentScript?.localName;</script>`,
      });
      // The script loads later than this image, as it often does.
      expect(await page.evaluate(() => (document.currentScript as Element | null)?.localName)).toBe(
        'img',
      );
      await leave(page, servers);
      expect(attacker.configRequests).toEqual([]);
      expect(servers.configRequests).toHaveLength(1);
      expect([...attacker.batches, ...servers.batches]).toEqual([]);
    } finally {
      await attacker.stop();
    }
  });

  test('stays out of a sandboxed frame', async ({ page, servers }) => {
    servers.pages.set('/', {
      headers: { 'Content-Security-Policy': 'sandbox allow-scripts' },
      body: `<script>addEventListener('load', () => setTimeout(() => fetch('/data/x'), 300));</script>`,
    });
    await page.goto(servers.site);
    await expect.poll(() => servers.callsTo('/data/x').length).toBe(1);
    await leave(page, servers);
    expect(servers.calls.filter(({ method }) => method === 'OPTIONS')).toEqual([]);
    expect(servers.callsTo('/data/x')[0].headers.traceparent).toBeUndefined();
    expect(servers.configRequests).toEqual([]);
    expect(servers.batches).toEqual([]);
  });

  test("a page's fetch that throws for it causes no error", async ({
    page,
    servers,
    open,
    noise,
  }) => {
    const head = `<script>const original = window.fetch;
      window.fetch = (url, init) => {
        if (init?.method === 'POST' && String(url).includes('/v1/rum')) throw new Error('blocked');
        return original(url, init);
      };</script>`;
    await open({ head });
    await page.waitForTimeout(5500);
    expect(servers.batches).toEqual([]);
    expect(noise).toEqual([]);
  });

  test('runs under a strict content security policy', async ({ page, servers, open, noise }) => {
    await open({
      headers: {
        'Content-Security-Policy':
          `default-src 'none'; script-src ${servers.obzly}; connect-src 'self' ${servers.obzly}; ` +
          `require-trusted-types-for 'script'; trusted-types 'none'`,
      },
    });
    await leave(page, servers);
    expect(servers.ofType('view')).toHaveLength(1);
    expect(servers.ofType('vitals')).toHaveLength(1);
    expect(noise.filter((line) => !line.includes('favicon'))).toEqual([]);
  });

  test('gets one global and no added fields', async ({ page, servers, open }) => {
    const globals = () =>
      page.evaluate(() =>
        Object.getOwnPropertyNames(window).filter((name) => !name.startsWith('__pw')),
      );
    await open({ script: false }, '/plain');
    const before = await globals();
    await open();
    expect((await globals()).filter((name) => !before.includes(name))).toEqual(['obzlyRum']);
    expect(await page.evaluate(() => Object.keys(window.obzlyRum ?? {}))).toEqual([
      'start',
      'stop',
    ]);
    await leave(page, servers);
  });

  test('own requests are not recorded', async ({ page, servers, open }) => {
    await open();
    await expect.poll(() => servers.batches.length, { timeout: 8000 }).toBe(1);
    await leave(page, servers);
    expect(servers.ofType('request')).toEqual([]);
  });

  test('keeps working offline, and sends later', async ({ page, servers, open, context }) => {
    test.skip(!isChromium(page), 'Playwright cannot take an installed Firefox offline');
    await open();
    await context.setOffline(true);
    await page.evaluate(() => fetch('/data/x').catch(() => {}));
    await page.waitForTimeout(5500);
    expect(servers.batches).toHaveLength(0);
    await context.setOffline(false);
    await expect.poll(() => servers.ofType('request').length, { timeout: 8000 }).toBe(1);
    expect(servers.ofType('request')[0].st).toBe(0);
  });
});
