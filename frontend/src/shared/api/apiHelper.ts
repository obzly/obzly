import RequestOptions from './RequestOptions';
import { accessTokenHelper } from './accessTokenHelper';
import { invalidateGetCache, sharedGet } from './getCache';
import { SESSION_MODE, SESSION_MODE_HEADER, refreshSession } from './session';

const REPEAT_TRIES_COUNT = 10;
const REPEAT_INTERVAL_MS = 3_000;

// A 4xx is the server's final answer: NonRetryableError skips makeRequest's retry loop,
// while a plain Error (network failure, 5xx) is retried.
class NonRetryableError extends Error {
  readonly status: number;

  constructor(message: string, status: number) {
    super(message);
    this.status = status;
  }
}

/** The HTTP status of a 4xx the server answered with, so callers can tell e.g. a 404 apart. */
export const getHttpStatus = (e: unknown): number | undefined =>
  e instanceof NonRetryableError ? e.status : undefined;

// "Site eu-west is unavailable (HTTP 503)" for a control-plane proxied call.
const unavailableMessage = (url: string, status: number): string => {
  const siteId = url.match(/\/sites\/([^/]+)\//)?.[1];
  const who = siteId ? `Site ${decodeURIComponent(siteId)}` : 'The server';
  return `${who} is unavailable (HTTP ${status}) - it may be restarting or deploying`;
};

const handleOrThrowMessageIfResponseError = async (
  url: string,
  response: Response,
  handleNotAuthorizedError = true,
) => {
  if (handleNotAuthorizedError && response.status === 401) {
    accessTokenHelper?.cleanAccessToken();
    window.location.reload();
  }

  if (response.status === 502 || response.status === 503 || response.status === 504) {
    // Usually a proxy/ingress page (HTML) while a Site is down or deploying;
    // the control plane's own JSON answer says why it couldn't reach one.
    let reason: string | undefined;
    try {
      reason = ((await response.json()) as { error?: string }).error;
    } catch {
      /* not JSON - an ingress page */
    }
    const siteId = url.match(/\/sites\/([^/]+)\//)?.[1];
    throw new Error(
      reason && siteId
        ? `Site ${decodeURIComponent(siteId)}: ${reason}`
        : unavailableMessage(url, response.status),
    );
  }

  if (response.status >= 400 && response.status <= 600) {
    // Read the body once as text, then try JSON: a Response body is one-shot, so a json()
    // then text() fallback lost the real error to "Body has already been consumed".
    let errorMessage: string | undefined;
    let bodyText = '';

    try {
      bodyText = await response.text();
    } catch {
      /* ignore - a body that can't be read at all just yields the status line */
    }

    if (bodyText) {
      try {
        const json = JSON.parse(bodyText) as { message?: string; error?: string };
        errorMessage = json.message || json.error;
      } catch {
        // Never show a page's source (an HTML error page) as the message.
        errorMessage = /^\s*</.test(bodyText) ? undefined : bodyText.slice(0, 300);
      }
    }

    const message =
      errorMessage ||
      (response.status >= 500
        ? unavailableMessage(url, response.status)
        : `${url}: HTTP ${response.status}`);
    // A 4xx won't succeed on retry, so it must not wait out the retry loop.
    if (response.status >= 400 && response.status < 500) {
      throw new NonRetryableError(message, response.status);
    }
    throw new Error(message);
  }
};

// The token is read at send time, so a retry after a refresh carries the new one.
const send = (url: string, optionsWrapper: RequestOptions): Promise<Response> => {
  const init = optionsWrapper.toRequestInit();
  const headers = new Headers(init.headers);
  const token = accessTokenHelper.getAccessToken();
  if (token) {
    headers.set('Authorization', token);
  } else {
    headers.delete('Authorization');
  }
  headers.set(SESSION_MODE_HEADER, SESSION_MODE);
  // include: the dev UI calls the API on another port and must send the session cookie.
  return fetch(url, { ...init, headers, credentials: init.credentials ?? 'include' });
};

// Shared and remembered GET answers belong to one user's session.
accessTokenHelper.onTokenChange(() => invalidateGetCache());

const makeRequest = async (
  url: string,
  optionsWrapper: RequestOptions,
  currentTry = 0,
  refreshed = false,
): Promise<Response> => {
  try {
    const response = await send(url, optionsWrapper);
    // An expired access token: renew it once and send again.
    if (response.status === 401 && !refreshed && accessTokenHelper.getAccessToken()) {
      if ((await refreshSession()) === 'ok') {
        return makeRequest(url, optionsWrapper, currentTry, true);
      }
    }
    await handleOrThrowMessageIfResponseError(url, response);
    return response;
  } catch (e) {
    if (e instanceof NonRetryableError || (e instanceof DOMException && e.name === 'AbortError')) {
      throw e;
    }

    if (currentTry < REPEAT_TRIES_COUNT) {
      await new Promise((resolve) => setTimeout(resolve, REPEAT_INTERVAL_MS));
      return makeRequest(url, optionsWrapper, currentTry + 1, refreshed);
    }

    throw e;
  }
};

// A write can change what any GET returns: later GETs must not reuse an earlier answer.
const sendWrite = async (
  url: string,
  optionsWrapper: RequestOptions,
  currentTry: number,
): Promise<Response> => {
  try {
    return await makeRequest(url, optionsWrapper, currentTry);
  } finally {
    invalidateGetCache();
  }
};

// Identical GETs at the same time share one request (see getCache.ts).
const getText = (
  url: string,
  optionsWrapper: RequestOptions,
  isRetryOnError: boolean,
): Promise<string> => {
  const currentTry = isRetryOnError ? 0 : REPEAT_TRIES_COUNT;
  if (optionsWrapper.getMethod() !== 'GET' || optionsWrapper.getBody()) {
    return sendWrite(url, optionsWrapper, currentTry).then((response) => response.text());
  }
  const key = `${url} ${optionsWrapper.getHeadersKey()} ${currentTry}`;
  return sharedGet(key, optionsWrapper.getSignal(), async (signal) => {
    const response = await makeRequest(url, optionsWrapper.setSignal(signal), currentTry);
    return response.text();
  });
};

export const apiHelper = {
  fetchPostJson: async <T>(
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<T> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .setMethod('POST')
      .addHeader('Content-Type', 'application/json')
      .addHeader('Accept', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    const response = await sendWrite(url, optionsWrapper, isRetryOnError ? 0 : REPEAT_TRIES_COUNT);

    return response.json();
  },

  fetchPostRaw: async (
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<string> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .setMethod('POST')
      .addHeader('Content-Type', 'application/json')
      .addHeader('Accept', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    const response = await sendWrite(url, optionsWrapper, isRetryOnError ? 0 : REPEAT_TRIES_COUNT);

    return response.text();
  },

  fetchPostBlob: async (
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<Blob> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .setMethod('POST')
      .addHeader('Content-Type', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    const response = await sendWrite(url, optionsWrapper, isRetryOnError ? 0 : REPEAT_TRIES_COUNT);

    return response.blob();
  },

  fetchGetJson: async <T>(
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<T> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .addHeader('Content-Type', 'application/json')
      .addHeader('Accept', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    // Parsed per caller: one caller changing its answer must not change another's.
    return JSON.parse(await getText(url, optionsWrapper, isRetryOnError)) as T;
  },

  fetchGetRaw: async (
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<string> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .addHeader('Content-Type', 'application/json')
      .addHeader('Accept', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    return getText(url, optionsWrapper, isRetryOnError);
  },

  fetchGetBlob: async (
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<Blob> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions()).addHeader(
      'Authorization',
      accessTokenHelper.getAccessToken(),
    );

    const response = await makeRequest(
      url,
      optionsWrapper,
      isRetryOnError ? 0 : REPEAT_TRIES_COUNT,
    );

    return response.blob();
  },

  fetchPutJson: async <T>(
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<T> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .setMethod('PUT')
      .addHeader('Content-Type', 'application/json')
      .addHeader('Accept', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    const response = await sendWrite(url, optionsWrapper, isRetryOnError ? 0 : REPEAT_TRIES_COUNT);

    return response.json();
  },

  fetchPatchJson: async <T>(
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<T> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .setMethod('PATCH')
      .addHeader('Content-Type', 'application/json')
      .addHeader('Accept', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    const response = await sendWrite(url, optionsWrapper, isRetryOnError ? 0 : REPEAT_TRIES_COUNT);

    return response.json();
  },

  fetchDeleteJson: async <T>(
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<T> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .setMethod('DELETE')
      .addHeader('Accept', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    const response = await sendWrite(url, optionsWrapper, isRetryOnError ? 0 : REPEAT_TRIES_COUNT);

    return response.json();
  },

  fetchDeleteRaw: async (
    url: string,
    requestOptions?: RequestOptions,
    isRetryOnError = false,
  ): Promise<string> => {
    const optionsWrapper = (requestOptions ?? new RequestOptions())
      .setMethod('DELETE')
      .addHeader('Accept', 'application/json')
      .addHeader('Authorization', accessTokenHelper.getAccessToken());

    const response = await sendWrite(url, optionsWrapper, isRetryOnError ? 0 : REPEAT_TRIES_COUNT);

    return response.text();
  },
};
