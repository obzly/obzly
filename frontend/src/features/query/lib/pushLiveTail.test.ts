import { afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('../../../constants', () => ({ getApiBase: () => '/api/v1' }));
vi.mock('../../../shared/api', () => ({ accessTokenHelper: { getAccessToken: () => 'Bearer t' } }));

const { startPushLiveTail } = await import('./pushLiveTail');

const streamOf = (lines: string[]) =>
  new ReadableStream<Uint8Array>({
    start(controller) {
      for (const line of lines) controller.enqueue(new TextEncoder().encode(`${line}\n`));
      controller.close();
    },
  });

const run = async (lines: string[]) => {
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => new Response(streamOf(lines), { status: 200 })),
  );
  const callbacks = { onReady: vi.fn(), onLog: vi.fn(), onError: vi.fn(), onExpired: vi.fn() };
  startPushLiveTail('p', null, callbacks);
  await vi.waitFor(() => {
    expect(callbacks.onError.mock.calls.length + callbacks.onExpired.mock.calls.length).toBe(1);
  });
  return callbacks;
};

describe('push live tail', () => {
  afterEach(() => vi.unstubAllGlobals());

  it('reconnects at once when the server ends a tail at its maximum age', async () => {
    const callbacks = await run(['{"type":"ready"}', '{"type":"end","reason":"max_age"}']);

    expect(callbacks.onReady).toHaveBeenCalledOnce();
    expect(callbacks.onExpired).toHaveBeenCalledOnce();
    expect(callbacks.onError).not.toHaveBeenCalled();
  });

  it('falls back when access is gone or the stream just drops', async () => {
    for (const lines of [
      ['{"type":"ready"}', '{"type":"end","reason":"forbidden"}'],
      ['{"type":"ready"}'],
    ]) {
      const callbacks = await run(lines);

      expect(callbacks.onError).toHaveBeenCalledOnce();
      expect(callbacks.onExpired).not.toHaveBeenCalled();
    }
  });
});
