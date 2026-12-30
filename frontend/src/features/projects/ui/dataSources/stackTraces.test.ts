import { describe, expect, it } from 'vitest';
import { parse } from 'yaml';

import { ERROR_LINE_PATTERN, buildKubernetesOtelConfig } from '../kubernetesOtelConfig';
import { kubernetesDataSource } from './kubernetesDataSource';
import { joinStackTracesYaml } from './stackTraces';

interface Operator {
  type: string;
  id: string;
  is_first_entry?: string;
  is_last_entry?: string;
  [key: string]: unknown;
}

const operators = parse(joinStackTracesYaml('  ')) as Operator[];

// expr's "x matches y", and, or, not as JavaScript. The collector itself was
// run on these samples by hand: this keeps the expressions as they were then.
function evaluate(expression: string, body: string): boolean {
  const js = expression
    .split(/("(?:[^"\\]|\\.)*")/)
    .map((part, i) =>
      i % 2 === 1
        ? `(new RegExp(${part}).test(body))`
        : part
            .replace(/body matches /g, '')
            .replace(/\bnot\b/g, '!')
            .replace(/\band\b/g, '&&')
            .replace(/\bor\b/g, '||'),
    )
    .join('');
  return new Function('body', `return ${js};`)(body) as boolean;
}

/** What the two recombine operators make of one stream's lines. */
function join(text: string): string[] {
  const drop = operators.find((o) => o.type === 'filter')?.expr as string;
  const [traceLines, traceEnds] = operators.filter((o) => o.type === 'recombine');
  const first: string[] = [];
  for (const line of text.split('\n')) {
    if (evaluate(drop, line)) continue;
    const starts = evaluate(traceLines.is_first_entry as string, line);
    if (starts || first.length === 0) first.push(line);
    else first[first.length - 1] += `\n${line}`;
  }
  const joined: string[] = [];
  let open = false;
  for (const entry of first) {
    if (open) joined[joined.length - 1] += `\n${entry}`;
    else joined.push(entry);
    open = !evaluate(traceEnds.is_last_entry as string, entry);
  }
  return joined;
}

const TRACES: Record<string, string> = {
  java: 'java.lang.IllegalStateException: order 12\n\tat com.example.Orders.find(Orders.java:12)\n\tat com.example.Orders$$Lambda/0x01.apply(Unknown Source)\nCaused by: java.sql.SQLException: closed\n\t... 12 more',
  python:
    'Traceback (most recent call last):\n  File "/app/a.py", line 3, in f\n    d["x"]\nKeyError: \'x\'\n\nDuring handling of the above exception, another exception occurred:\n\nTraceback (most recent call last):\n  File "/app/b.py", line 9, in g\nValueError: bad order 12',
  node: "/app/index.js:3\n  throw new Error('x');\n  ^\n\nTypeError: x is undefined\n    at foo (/app/index.js:3:9)\n    at async run (/app/index.js:8:3) {\n  code: 'E_X'\n}",
  go: 'panic: index out of range [5] with length 3\n\ngoroutine 1 [running]:\nmain.(*Server).handle(0xc000012345, {0x1, 0x2})\n\t/app/server.go:8 +0x1d\nmain.main()\n\t/app/main.go:8 +0x1d\ncreated by net/http.(*Server).Serve in goroutine 1\n\t/usr/local/go/src/net/http/server.go:3 +0x4a',
  dotnet:
    'fail: Shop.Orders[0]\n      System.InvalidOperationException: closed\n         at Shop.Orders.Save() in /src/Orders.cs:line 12\n--- End of stack trace from previous location ---',
  php: 'PHP Fatal error:  Uncaught Exception: x in /app/a.php:3\nStack trace:\n#0 /app/a.php(5): f()\n#1 {main}\n  thrown in /app/a.php on line 3',
};

describe('joinStackTracesYaml', () => {
  it.each(Object.entries(TRACES))(
    'Test_JoinStackTraces_WhenATraceIsBetweenLogs_MakesOneLog (%s)',
    (_, trace) => {
      const lines = trace.split('\n').filter((line) => line.trim() !== '');
      expect(join(`listening on 3000\n${trace}\nrequest 1 done`)).toEqual([
        'listening on 3000',
        lines.join('\n'),
        'request 1 done',
      ]);
    },
  );

  it('Test_JoinStackTraces_WhenLinesAreLogsOfTheirOwn_KeepsThemApart', () => {
    const lines = [
      '{"level":"info","msg":"a"}',
      '  {"level":"info","msg":"b"}',
      '  2026-12-29 10:00:00 INFO own log',
      '   ERROR own log',
      'at 10:00 the job started',
      'handler.done(order 12)',
      'I1229 10:00:00.000001       1 x.go:1] started',
      'level=info msg="created by hand"',
      '2026-12-29 ERROR failed: TypeError: x',
    ];
    expect(join(lines.join('\n'))).toEqual(lines);
  });

  it('Test_JoinStackTraces_IsBoundedAndPerContainerStream', () => {
    const joins = operators.filter((o) => o.type === 'recombine');
    expect(joins).toHaveLength(2);
    for (const operator of joins) {
      expect(operator).toMatchObject({
        source_identifier: 'attributes["obzly.log_source"]',
        max_batch_size: 1200,
        max_log_size: 65536,
      });
    }
    // The second waits longer: the first holds a last line back for its own second.
    expect(joins.map((o) => o.force_flush_period)).toEqual(['1s', '3s']);
    const source = operators.find((o) => o.type === 'add');
    expect(source?.value).toContain('log.file.path');
    expect(source?.value).toContain('log.iostream');
    expect(operators[operators.length - 1]).toMatchObject({ type: 'remove', field: source?.field });
    // Lines in front that belong to nothing stay a log each.
    expect(joins[0].max_unmatched_batch_size).toBe(1);
  });

  it('Test_KubernetesManifest_JoinStackTraces_IsOnUnlessSwitchedOff', () => {
    const build = (joinStackTraces: string) =>
      kubernetesDataSource.build({
        baseUrl: 'https://obzly.example.com',
        apiKey: 'k',
        fieldValues: { namespace: 'obzly-otel', joinStackTraces },
      }).content;
    const field = kubernetesDataSource.fields.find((f) => f.key === 'joinStackTraces');
    expect(field?.defaultValue).toBe('yes');
    expect(build('yes')).toContain('id: join_trace_lines');
    // Joined logs are larger: a batch is split before Obzly would refuse it.
    expect(build('yes')).toContain('max_size: 5000000');
    expect(build('no')).not.toContain('recombine');
    expect(build('no')).not.toContain('max_size: 5000000');
  });

  it('Test_KubernetesManifest_WhenAnErrorHasNoLevel_IsAnError', () => {
    const manifest = buildKubernetesOtelConfig({
      baseUrl: 'https://obzly.example.com',
      apiKey: 'k',
      namespace: 'obzly',
    });
    const statement = manifest
      .split('\n')
      .find((line) => line.includes('"error") where') && line.includes('Traceback'));
    expect(statement).toContain(`IsMatch(log.body, "${ERROR_LINE_PATTERN}")`);
    const isError = new RegExp(JSON.parse(`"${ERROR_LINE_PATTERN}"`) as string);
    for (const trace of ['java', 'python', 'go', 'php']) expect(TRACES[trace]).toMatch(isError);
    for (const line of [
      'TypeError: x is undefined',
      "thread 'main' panicked at src/main.rs:2:5:",
      'Exception in thread "main" java.lang.RuntimeException: x',
      'fatal error: all goroutines are asleep',
    ]) {
      expect(line).toMatch(isError);
    }
    for (const line of ['Errors: 0', 'ErrorCount: 3', 'no panic: fine', 'Error handling is on']) {
      expect(line).not.toMatch(isError);
    }
  });
});
