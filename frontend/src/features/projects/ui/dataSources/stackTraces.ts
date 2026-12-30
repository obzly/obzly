// Joins the lines of one stack trace into one log, in the file_log receiver:
// container runtimes store a line per log, so an error of 30 lines was 30 logs
// (and most of a Site's patterns), of which only the first had a level.
// Tested on otelcol-contrib 0.166.0 with Java, Python, Node.js, Go, .NET and
// PHP traces.

// What a trace may hold: lines past these stay a log each. Per file and
// stream, so a node's readers hold a few MiB at most. (A Java StackOverflowError
// has 1024 frames.)
const MAX_LINES = 1200;
const MAX_BYTES = 64 * 1024;

// Lines that go on with the log before them.
const CONTINUATION_PATTERNS = [
  // Frames and details are indented; an indented line of its own starts with a
  // time or a level, or is a whole JSON object.
  String.raw`Caused by: `,
  String.raw`at (?:async )?\S+?(?: ?\(.*\)|:\d+:\d+)$`,
  String.raw`--- End of `,
  // PHP.
  String.raw`Stack trace:$`,
  String.raw`#\d+ (?:/|\{main\}|\[internal function\])`,
  // The end of a printed object.
  String.raw`[}\])]+[,;]?$`,
  // Go: "goroutine 1 [running]:", "main.run(0x1, {0x2, 0x3})", "created by ...".
  String.raw`goroutine \d+ \[[^\]]*\]:$`,
  String.raw`\[signal `,
  String.raw`created by \S+`,
  String.raw`panic\((?:0x|\{)`,
  String.raw`[\w./()*\[\]-]+\.[\w.()*\[\]-]+\((?:|(?:0x|\{0x|\.\.\.).*)\)$`,
  // Python, between two errors.
  String.raw`During handling of the above exception, another exception occurred:$`,
  String.raw`The above exception was the direct cause of the following exception:$`,
];

const INDENTED = String.raw`^[ \t]`;
const OWN_LOG = String.raw`^[ \t]+(?:\d{4}-\d\d-\d\d|\d\d:\d\d:\d\d|\[?(?:TRACE|DEBUG|INFO|NOTICE|WARN|WARNING|ERROR|CRITICAL|FATAL)\b|\{.*\}$)`;

// A Python traceback's last line, the error itself, isn't indented, nor is
// what Node.js prints after the "^" under the failing line.
const UNFINISHED_PATTERNS = [
  String.raw`^Traceback \(most recent call last\):(?:\n[ \t].*)*$`,
  String.raw`\n(?:During handling of the above exception, another exception occurred|The above exception was the direct cause of the following exception):$`,
  String.raw`^\S*:\d+\n.*\n[ \t]*\^+$`,
];

/** A regular expression as an expr string inside a single-quoted YAML scalar. */
function quoted(pattern: string): string {
  return `"${pattern.replace(/\\/g, '\\\\').replace(/"/g, '\\"').replace(/'/g, "''")}"`;
}

const CONTINUES = `body matches ${quoted(`^(?:${CONTINUATION_PATTERNS.join('|')})`)}`;
const UNFINISHED = `body matches ${quoted(UNFINISHED_PATTERNS.map((p) => `(?:${p})`).join('|'))}`;

/** file_log operators for after the container operator. */
export function joinStackTracesYaml(indent: string): string {
  const recombine = (id: string, boundary: string, wait: string, note: string[]) => [
    ...note.map((line) => `# ${line}`),
    '- type: recombine',
    `  id: ${id}`,
    `  source_identifier: attributes["obzly.log_source"]`,
    '  combine_field: body',
    `  ${boundary}`,
    '  overwrite_with: oldest',
    `  max_batch_size: ${MAX_LINES}`,
    `  max_log_size: ${MAX_BYTES}`,
    `  force_flush_period: ${wait}`,
  ];
  return [
    '# Joins the lines of a stack trace into one log. The parts below go together.',
    '# Blank lines first: they would cut a trace in two.',
    '- type: filter',
    '  id: drop_blank_lines',
    `  expr: 'body matches "^\\\\s*$"'`,
    '# Lines are only joined within one container and output stream.',
    '- type: add',
    '  id: name_log_source',
    '  field: attributes["obzly.log_source"]',
    `  value: 'EXPR(attributes["log.file.path"] + ":" + attributes["log.iostream"])'`,
    ...recombine(
      'join_trace_lines',
      // max_unmatched: an app that indents every line keeps a log per line.
      `max_unmatched_batch_size: 1\n  is_first_entry: 'not (${CONTINUES} or (body matches ${quoted(INDENTED)} and not (body matches ${quoted(OWN_LOG)})))'`,
      '1s',
      [
        `Up to ${MAX_LINES} lines or ${MAX_BYTES / 1024} KiB a log; the last one waits a second for more lines.`,
      ],
    ),
    // Longer than the first part's wait: that holds the error line back when a
    // container writes nothing after it.
    ...recombine('join_trace_ends', `is_last_entry: 'not (${UNFINISHED})'`, '3s', [
      "A Python traceback ends with a line that isn't indented.",
    ]),
    '- type: remove',
    '  id: forget_log_source',
    '  field: attributes["obzly.log_source"]',
  ]
    .join('\n')
    .replace(/^/gm, indent);
}
