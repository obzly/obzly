# Searchable IDs in application logs

How to make the IDs and decisions in your application's logs searchable as fields. Fields can be
filtered, grouped and counted in the Logs page, in SQL mode and through MCP. A text search only
finds lines.

## What you can search without fields

A bare word in the search bar searches the message.

- **ID-like terms match whole tokens.** An ID-like term is 12 or more letters and digits with at
  least one digit, or a UUID, for example a 24-character hex order ID. Searching
  `5f2b9c0e8a1d4e7f9b3c2a10` skips every segment whose token index doesn't hold it, so a rare ID is
  found quickly even over days.
- **Shorter values match anywhere.** A short value such as `MID-204` or a rule name matches as a
  substring, at the cost of reading every line in the window.

Text search doesn't let you filter by a value, group by it, or ask "how many per merchant". For
that, the value has to be a field.

## Getting fields

A log's fields come from three places. All of them are normalized to underscore names: `http.route`
becomes `http_route`.

| Source | When |
|---|---|
| OTLP attributes (record, scope and resource) | Always. Set them in your SDK or collector. |
| A JSON message's keys | Project setting **Parse JSON messages into fields** is on |
| A plain-text message's `key=value` pairs | Project setting **Parse key=value messages into fields** is on |

Both settings are in **Project → Settings → Log parsing** and are off by default. They apply to
logs received after you turn them on.

### What gets taken from a message

The message itself is always stored whole, so anything not taken stays searchable in it. A log's
own attributes win over a parsed key with the same name.

**JSON messages.** A message that is a JSON object adds its keys:
- Nested objects are joined with `_` down to three levels: `{"routing":{"selected":{"mid":"MID-1"}}}`
  gives `routing_selected_mid`.
- Deeper objects and arrays are stored as compact JSON text.
- `null` values are skipped.
- Numbers keep every digit.
- `message`, `msg`, `level` and `timestamp` aren't added, since every log has them as columns.
- If the log arrived without a level (no OTLP severity, no REST `level`), the message's level is
  used: the first of `level`, `severity`, `loglevel`, `log_level`, `levelname` or `log.level`
  (also nested as `{"log":{"level":…}}`), case ignored. pino's numeric levels (10 to 60) count
  too. A level the sender set always wins, and an unknown one leaves the log at info.

**key=value messages.** A plain-text message adds its pairs:
- A key starts with a letter or `_` (up to 64 characters of letters, digits, `_`, `.`, `-`) and
  must follow the start of the message, whitespace, or one of `, ; ( [ { |`.
- A value is quoted (`"…"` or `'…'`) or runs to whitespace or `, ; ) ] } |`.
- A URL's query string (`?order=7&step=2`) isn't split. The first value of a repeated key wins.
- Only the first 16 KB of a message are read.

**For both:**
- At most 64 fields of 1 KB each are taken from one message.
- `message`, `msg`, `level`, `timestamp`, `@timestamp` and `@version` are skipped, because the log
  already has them as columns.

Then, in **Settings → Promoted log fields**, promote the fields you filter on most (up to 8 strings
and 4 numbers). They become columns, so filters on them don't read each log's JSON.

## Example: a payment service in Java / Spring Boot

Contoso Pay routes each payment to one of several merchant accounts (MIDs). To answer "why did this
payment go to MID-204" and "how many payments did each rule send to each MID today", the service:

1. **Logs one line per routing decision, with the decision in it:**

   ```java
   log.info("routing decision {} {} {} {}",
       kv("event", "routing.decision"),
       kv("ruleName", rule.name()),
       kv("eligibleMids", candidates),   // [{"mid":"MID-204","weight":70},{"mid":"MID-311","weight":30}]
       kv("selectedMid", chosen.mid()));
   ```

   `kv` is `net.logstash.logback.argument.StructuredArguments.kv`.

2. **Puts the transaction IDs in the MDC** at request entry, so every line of the request carries
   them:

   ```java
   MDC.put("purchaseId", purchase.id());
   MDC.put("customerTransactionId", purchase.customerTransactionId());
   try { chain.doFilter(request, response); } finally { MDC.clear(); }
   ```

   With virtual threads or executors, copy the MDC into the tasks you hand work to (a Spring
   `TaskDecorator`).

3. **Writes the console as JSON**, one object per line:
   - Spring Boot 3.4 or later: `logging.structured.format.console=logstash`;
   - earlier: a logback `ConsoleAppender` with `net.logstash.logback.encoder.LogstashEncoder`.

   Each line then holds `level`, `logger_name`, `message`, the MDC keys and the `kv` arguments.
   A stack trace stays inside its line.

4. **In Obzly:** turns on **Parse JSON messages into fields**, then promotes `purchaseId`,
   `customerTransactionId`, `ruleName` and `selectedMid`.

**Querying it:**
- Search `event=routing.decision AND ruleName=EU-cards` finds that rule's decisions.
- Search `purchaseId=5f2b9c0e8a1d4e7f9b3c2a10` finds every line of one payment.
- In SQL mode:

  ```sql
  SELECT json_extract_string(fields, '$.ruleName')    AS rule,
         json_extract_string(fields, '$.selectedMid') AS mid,
         count(*)                                     AS decisions
  FROM logs
  WHERE json_extract_string(fields, '$.event') = 'routing.decision'
  GROUP BY 1, 2 ORDER BY decisions DESC
  ```

- MCP's `query_logs_sql` runs the same query for Claude.

**If the app can't change yet.** When its lines already read like
`Routing done purchaseId=5f2b… rule=EU-cards mid=MID-204`, turn on **Parse key=value messages into
fields** instead; `purchaseId`, `rule` and `mid` become fields.

Never log cardholder data (card number, CVV, expiry) or secrets. Masked values only.

### Kubernetes

The Obzly Kubernetes agent (Data sources → Kubernetes) reads each container's stdout and stderr.
- **Log to the console, not to files inside the container:** files there aren't collected.
- **Levels:** the agent takes the level from a JSON line's `level`, `severity` or `lvl` key, or a
  `level=` pair, and only when the value is a level name (`info`, `WARN`, `error`, …). `level=GOLD`
  is your data, not a level.
- **Agent configs from before this was added** guess more loosely. Regenerate yours from Data
  sources.

## Logs Obzly keeps instead of refusing

A sender doesn't retry one log of an accepted batch, so Obzly keeps the logs it once refused on their
own and notes what it changed:

| Log | Stored as | Note field |
|---|---|---|
| Unknown or missing level | `info` | `obzly_original_level` (when one was sent) |
| Over the project's maximum log size | message cut to fit | `obzly_truncated_bytes` (the original message size) |
| Timestamp more than 5 minutes ahead, or outside years 1700–2199 | arrival time | `obzly_original_timestamp` |

A log with an empty (or whitespace-only) message is still refused (`MESSAGE_EMPTY`), and listed in
the response's `errors`. These are usually blank lines between the parts of multi-line output (stack
traces, pretty-printed JSON), so nothing is lost. The Kubernetes and Docker collector configs from
Data sources drop them before sending (`filter/blank_lines`); regenerate an older config to get it.

A whole batch can still be refused: missing or wrong API key, domain or IP filter, too many logs or
bytes in one request, the project's rate limit, or a full ingest buffer.
- Rate limits and a full buffer answer 429 or 503, which senders retry.
- **Data sources → Ingestion status**, and MCP's `ingestion_status`, list refusals of the last
  24 hours by reason, with the sources that sent records refused one by one (such as
  `MESSAGE_EMPTY`). Click a reason for what it means and how to stop it, its sources, and samples
  of the newest refused records (time, level, the start of the message or what a blank one was
  made of, and up to 20 fields), each with a link to Logs one minute either side of it on the same
  pod or service. Requests refused as a whole (size, rate limit) have no source or sample.
