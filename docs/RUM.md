# Real user monitoring (RUM)

Since v1.3.7. A small script on your website reports how pages load and behave in visitors' own
browsers. The results are on the **Real users** page of a project:

- page views and Web Vitals (LCP, INP, CLS, FCP, TTFB) by page, browser, device, country and release
- uncaught JavaScript errors, grouped
- `fetch` and XHR requests: time, failures and, if you turn it on, a link to the backend trace
- sessions: what one visitor's tab did, in order

Not included: session replay, clicks, console output, user ids, custom attributes, source maps,
resource waterfalls, data from other browser SDKs, and alerts or dashboard panels on RUM data.

## Set it up

1. On a control plane, the root admin turns on **Visitor data (RUM)** for the Site (Settings →
   Sites). It is off by default.
2. Make sure visitors can reach the [paths below](#what-to-publish).
3. A project admin adds a web app under Real users → Web apps: a name and the addresses of the site,
   separated by commas. `https://*.example.com` covers every subdomain, but not `example.com`
   itself. Plain `http` works only for localhost.
4. Put the snippet shown there in the `<head>` of every page:

```html
<script async crossorigin="anonymous"
  src="https://rum.example.com/rum/v1/obzly-rum.js"
  data-site="us-east"
  data-key="obz_rum_0123456789abcdef"></script>
```

- **Keep `crossorigin="anonymous"`.** Without it, browsers hide failures that pass through another
  site's script from the page's own error handling. The script then leaves `fetch`, XHR and the
  browser's history alone: no requests and no trace links are recorded. Route changes are still
  noticed in Chrome 102, Firefox 147 and Safari 26.2 or later. Older browsers notice them only at the
  Back and Forward buttons and at the next error, so some views are missing or counted late.
- `data-site` is needed only when a control plane passes the data on.
- `data-release="2.4.1"` is optional and lets you compare releases (up to 64 characters).
- If your site has a Content-Security-Policy, allow the script's address in `script-src` and
  `connect-src`.
- A page that loads a script trusts its host. To pin the script, host a copy of `obzly-rum.js`
  yourself and add `data-endpoint="https://rum.example.com"`, so it still sends to Obzly. Keep
  `obzly-rum` in the file name. On another origin than the page, the copy needs an
  `Access-Control-Allow-Origin` header.
- The script does nothing in a sandboxed frame without an origin of its own (`<iframe sandbox>`
  without `allow-same-origin`).

The script is one file of about 10.7 KB gzipped (the build fails above 12 KB). In a test page with 20
requests it used about 4 ms of main-thread time, or 16 ms on a processor slowed down 4 times. It
usually sends one request per page visit, when the page is left. Browsers cache it for a day, so a new
version reaches everyone within about two days. Turning a web app off works within minutes.

### Consent

With **Wait for consent** on, the script collects and stores nothing until the page calls
`obzlyRum.start()`. It only loads itself and its settings from Obzly, so your load balancer sees the
visitor's IP address, as with any request. If that needs consent too, add the script tag only after
the visitor agrees.

The script loads in the background, so `obzlyRum` may not exist yet when your page wants to call it.
Do all three:

```html
<!-- The visitor agreed on an earlier page: start once the script is there. -->
<script async crossorigin="anonymous" src="…" data-site="…" data-key="…"
  onload="if (hasConsent()) obzlyRum.start()"></script>
```

```js
// The visitor agrees now.
window.obzlyRum?.start();

// The browser brought the page back (Back button): it waits for start() again.
addEventListener('pageshow', (event) => {
  if (event.persisted && hasConsent()) window.obzlyRum?.start();
});
```

`hasConsent()` stands for your own check. After the Back button, `start()` begins a new session.

`obzlyRum.stop()` stops collecting, drops what wasn't sent yet and forgets the session. It applies to
the current page only. For a visitor who opted out, call it on every page (from the script tag's
`onload`) and again when the browser brings a page back, or leave the script tag out.

## What to publish

Visitors' browsers must reach these paths, and nothing else of Obzly:

| | Script | Data |
|---|---|---|
| Control plane | `/rum/v1/*` | `/ingest/<siteId>/v1/rum` and `/ingest/<siteId>/v1/rum/config` |
| Single install | `/rum/v1/*` | `/v1/rum` and `/v1/rum/config` |

- Use a separate host name if you can, for example `rum.example.com`, and set it in
  `RUM_PUBLIC_HOSTS`. Obzly then answers only these paths and the health check
  `/api/v1/system/health` on it: no sign-in page and no API. The Web apps page then shows the
  snippet with the first of these names.
- That setting goes by the host name in the request, which a stranger can choose. **The public load
  balancer must route only the RUM host name** to Obzly, and ideally only these paths.
- Don't publish all of `/ingest/`: the rest of it is the relay for AI tools.
- `TRUSTED_PROXIES` must be right on whatever visitors reach first, or every visitor looks like one
  address, the address limit stops real visitors and countries are wrong. A single install warns
  project admins on the Web apps page. For a Site behind a control plane, look at the control
  plane's own Site health.

## How data reaches a private Site

`visitor's browser → control plane /ingest/<siteId>/v1/rum → Site /v1/rum`

This traffic is anonymous, so the control plane keeps it apart from everything else:

- It keeps each Site's list of web apps in memory, refreshed every 30 seconds and usable for 10
  minutes if the Site can't be reached. Unknown keys and sites that aren't allowed are refused there
  and never reach the Site.
- It reads a request's whole body before it takes one of the Site's places, so a slow sender never
  holds one. Each replica passes on at most 32 requests at a time to a Site, of which 16 for one web
  app and 8 from one visitor address. A request waits up to half a second for a place and then gets a
  503. The AI relay has its own places, so neither can starve the other.
- It passes on only the data, the browser's name, the page's origin and the visitor's network (the
  address with its last part removed), signed so the Site knows where they came from.
- It ignores cookies and answers with only a status. A Site that doesn't exist or has visitor data
  off looks the same as an unknown key.

## The public key

The key is visible in the page, so it can do only one thing: send visitor data for one web app. It
can't read anything or send logs, and neither the snippet nor any answer shows the project id. Only
project admins manage web apps. The audit log records every change, and every setting a new web app
has that isn't the default.

A program outside a browser can pretend to be an allowed site. The limits below contain the damage,
but the numbers can't be verified.

## Limits

| Limit | Value |
|---|---|
| Request | 64 KB, 50 events, not compressed |
| Time to arrive | 10 s, and at least 3 KB (or all of it) within 3 s |
| Per web app | 100 events/s with bursts to 500 |
| Per web app and day (UTC) | 2 million events unless changed, or 2 KB of stored data for each event of the limit (about 4 GB), whichever comes first |
| Per visitor address | 20 requests/s with bursts to 60 |
| Per visitor address and web app | 50 events/s with bursts to 250, and 10% of the daily limit |
| All web apps of a Site without rate limits | 10,000 events/s with bursts to 20,000, together; one web app at most 80% of it |
| Uploads at once, control plane | 512; 256 for one Site, 128 for one web app, 16 from one address. With those that have arrived and wait for a place at the Site: 384 for one Site, 256 for one web app |
| Uploads at once, Site | 512; 128 for one web app, 16 from one address |
| Error message and stack | 2 KB and 8 KB of stored JSON; the rest is cut. The script itself sends at most 1,024 and 2,048 characters |
| Page and request address, LCP element | 1 KB and 600 bytes of stored JSON; the rest is cut |
| Event age | 1 hour |
| Web apps | 20 per project |

**The limits protect Obzly, not the completeness of the numbers.** The key is public, so many addresses
together can use up a web app's events, and real visitors are then refused. Stop such a flood in front
of Obzly, with a WAF or a load balancer rule on the RUM host name.

- **Address share:** the 10% of the daily limit comes back evenly over 24 hours, so one address can
  send up to about 20% in its first 24 hours. An office behind one address shares it, so mind it when
  you set a low daily limit. Over it, `Retry-After` says how long to wait. The script gives up for
  that page when it has to wait over 5 minutes.
- **Large events:** a request that is stored as more than 2 KB per event takes one event from the
  address's two shares for every 2 KB, so large events can't use up the day's storage from a few
  addresses. The shares are charged once a request is accepted, so requests sent at the same moment
  can go over them. That only matters with a daily limit below about 3,000.
- **IPv6** addresses are grouped by /64 everywhere.
- **What is counted where:** the web app's limits are shared by all replicas. Address limits, uploads
  and the limit for web apps without rate limits count in the memory of each API or control plane
  replica. The daily limit is shared every second, so it can be passed by about a second of traffic
  per replica.
- **Turning the rate limits off** for a web app (project admins) removes the four *Per* rows of the
  table. The rest stays: the 10,000 events/s, the size checks, the uploads at once and the places for
  passing requests on. All web apps without rate limits on a Site share the 10,000 events/s, also
  across projects. One web app can use at most 80% of it, so a flood of one leaves room for the
  others. Visitor data still can't push out logs, but a lot of it makes log search in that
  project slower.
- **Turning them on again:** events that arrived while they were off count towards the day. If that is
  over the daily limit, nothing is collected until 00:00 UTC. The form says so before you save.
- **Slow senders:** once more than half of the uploads of a replica, Site or web app are taken, one
  address may hold only 4. When a web app's uploads are all taken, a visitor who has none takes the
  place of the oldest one that has been running for over a second. That one is cut off with a 503.
  Very many addresses together can still fill them.
- **The organization's plan:** its logs per second limit also applies to a project's visitor events,
  with bursts to 5 times, as a budget of their own. It applies with the rate limits off too.
- **Logs come first:** RUM is refused once the logs queue is half full, so backend logs keep the other
  half.
- Unknown fields are dropped, texts are cut and numbers are kept in range.
- Crawlers and Obzly's own probes are left out.
- Events are grouped for up to one second before they are queued. A crash can lose that second.

### What was refused

What a Site refuses is on the project's ingestion status page. What the control plane refuses is only
in its metric. The two metrics:

- `obzly_rum_relay_requests_total{site,result}` on the control plane. Watch `uploads_full` (all
  uploads taken), `address_uploads` (one address's uploads taken), `busy` (no place within half a
  second), `address_limit`, `app_limit`, `site_limit` (the Site just said that it takes nothing more
  from a web app without rate limits; remembered for at most 3 seconds), `site_unavailable` and
  `site_refused` (the Site said no; its own metric has the reason).
- `obzly_rum_requests_total{result}` on the Site. Watch `uploads_full`, `address_uploads`,
  `address_limit` and `app_limit` as above, `daily_limit`, `site_limit` (the limit for web apps without
  rate limits, or the organization's plan), and `queue_full` and `busy` (the events couldn't be queued).

## Reading the numbers

Ranges are 1 hour, 24 hours, 7 days and 30 days (UTC days, including today), with one filter at a
time. Unknown is shown as unknown, never as 0.

- **Single-page apps:** route changes count as views, but Web Vitals are for the page that was loaded.
- **Sessions are estimates** where hours are added up: usually within 2% for a whole web app and 7%
  for one page, browser, country or release.
- **Sites that wait for consent** count too many sessions. A page that comes back with the Back or
  Forward button starts a new session at `start()`, even if consent was never withdrawn, so one visit
  is shown in several pieces. Compare session numbers only between sites with the same setting.
- **A filter over more than 24 hours** gives totals, vitals and the chart, but no lists. One page or
  one error combined with another filter works only up to 24 hours.
- **Lists hold the top entries:** per web app and hour, 100 pages, 100 error groups and 50 requests.
  Other pages are counted together as "other"; other errors and requests are missing from the lists
  of longer ranges, but not from the totals.
- **`partial`** in an answer means that part of the range has no numbers yet, or that a storage quota
  deleted some of its events. For the page and error lists it also means that entries may have been
  left out, so rows can be missing or too low. A CSV export says so in its last row.
- **Error groups:** the same error from Chrome and Firefox is one group if its name and message match.
  Only the last part of a function's name counts (`Cart.pay` is `pay`), so two methods of the same
  name in one file share a group if the error is the same too.
- **Rejected plain objects** (`Promise.reject({ message: '…' })`) aren't read, since they may hold
  visitor data. They appear as `[object Object] was thrown`.
- **Order on the overview:** pages by slowest LCP and requests by slowest p75, without those under 1%
  of traffic. Error messages are cut to 300 characters in lists.
- **Session list:** the latest 24 hours. A single session is looked for up to 14 days back, for at
  most 10 seconds. If that isn't enough, the answer says how far it got.
- **Not recorded:** requests made before the script has loaded, requests the page cancels, and the
  last data of a visit in browsers without `fetch` keepalive.
- **A visitor who leaves with many errors:** a browser sends only a limited amount of data while a page
  is left. Views, vitals and requests go first, so it's errors that may be missing.
- **Safari** isn't part of the automated tests. It was checked by hand in the WebKit of macOS 27, where
  views, errors, requests, LCP, INP, FCP and TTFB arrived. Older versions may lack some vitals.

## Storage

Events go to their own `rum` stream on the existing log storage. They don't appear in log search. They
are kept for 14 days and the summaries for 90, or less if the organization's plan says so.

Visitor events have the same storage quotas (number and size) as the project's logs, as a second
budget beside them. So visitor events never push out logs, and a project can store up to its quota in
logs and the same again in visitor events. The project's own quotas apply only while the project's
rate limiting is on; the organization's plan always does. Over a quota, the oldest events go first. An
hour that loses events before its summary was built is shown as `partial`, or left out of the chart if
it may have lost all of them. Hours summarised earlier keep their full numbers.

Hourly and daily summaries in Postgres feed the charts. Each hour is built once, after its late events
have arrived, and never changes, so deleting old events can't blank it. If the workers are down so
long that the events expire first, that hour stays missing and the reports say `partial`.

Deleting a web app removes its summaries at once and hides its events, which expire within 14 days.

## Sizing

Measured on a laptop that was busy with other work, so take them as a guide:

| What | Measured |
|---|---|
| Receiving one page's events (5) | 0.1 to 0.16 ms of one core |
| Receiving a full request (50 events) | about 0.6 ms of one core |
| Refusing a request before its body is read | under 0.01 ms |
| Passing a request on (control plane) | about 0.08 ms of one core |
| Postgres, 2 million events a day | about 50 MB per web app |
| Building one hour's summary, same volume | up to 0.4 s |
| Overview, same volume | 0.5 s for 24 hours, about 1 s for 7 or 30 days |

A request over an event limit is refused before its body is read if nothing is left, which is the usual
case in a flood. If something is left, but not enough for all its events, the body is read and decoded
first. That costs more, but the events aren't masked or stored.

Each API replica holds at most 16 MB of events waiting to be queued, and each API or control plane
replica at most 32 MB of requests being read. On a worker, building the summaries may use an eighth of
the memory (256 to 512 MB, for two projects at a time). Its search handle for RUM events is capped at
64 MB, since a worker doesn't search them. Reports read at most 30 seconds, 4 at a time per user, and
stop when the reader leaves. Object storage use hasn't been measured.

## Trace links

Off by default. With **Link requests to backend traces** on, the script adds a `traceparent` header
to requests to the page's own site, and to other addresses only if listed (exact addresses, no `*`).

**Why it is off:** a request to your own site that is redirected to another one, such as a download
that moves to a CDN, fails if that other site doesn't accept the header. The script can't know about
the redirect beforehand. Turn links on only if your site has no such redirects. Other listed
addresses must accept the header too (CORS).

Backends that follow the caller's sampling decision keep every trace linked this way, which can raise
trace volume. Sessions that aren't kept send no header. The first HTML request can't be linked. A
header the page set itself is never changed. Obzly recognises spans whose parent is the browser, so
trace counts stay right.

## Privacy

- Everything after `?` or `#` is removed from page and request addresses, and ids and emails in them
  are masked, in the browser and again on arrival. Package versions such as `vue@3.4.0` stay.
- In error messages and stacks, these are masked too, in the browser and again on arrival: query
  strings and everything after `#` in addresses, emails, numbers of 6 or more digits, JWTs, any
  `Bearer` or `Basic` value after `Authorization:`, elsewhere only those of 16 or more characters with
  a digit, a capital letter or one of `. _ ~ + / =`, and values written like `token=…` or
  `"password": "…"` (names ending in token, secret, password, passwd, pwd, API key or session id).
  Other text stays as the page wrote it, for example `password: hunter2` or a short `Bearer` value on its own, so don't
  put secrets or names into error messages.
- IP addresses are used for the limits and the country, then dropped. Obzly's request log leaves them
  out for these paths and for the script. Its warning about a missing `TRUSTED_PROXIES` names only the
  network there (/24, or /48 for IPv6). Your load balancer may still log full addresses. The country
  can be turned off.
- No cookies. The session id lives in the browser tab (`sessionStorage`) and ends after 30 idle
  minutes or 4 hours. **Remember the session in the tab** can be turned off.
- One visitor's events can't be deleted on their own, which is why they are kept for a short time and
  hold no user id.

Whether you need consent depends on where your visitors are. The site owner decides that.

## Upgrading

Workers first, then the API, then the control plane. See v1.3.7 in the
[upgrade runbook](runbooks/upgrade.md#releases-that-need-action). Probes don't change.

## MCP tools

Seven read-only tools read the same data with the same access checks: `rum_apps`, `rum_overview`,
`rum_pages`, `rum_errors`, `rum_error`, `rum_sessions` and `rum_session`. They have their own toolset,
`rum`. Text from visitors is always marked as untrusted. See [MCP_ACCESS.md](MCP_ACCESS.md).
