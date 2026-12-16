# Using it from an AI agent

Back to the [README](../README.md).

## Using it from an AI agent (`gmeter mcp`)

`gmeter mcp` serves Gmeter over the [Model Context Protocol](https://modelcontextprotocol.io), on stdin and stdout, so
an AI agent can load test a service and read an answer it can rely on. The MCP tools are part of the same Gmeter binary.

Add it to your client:

```
claude mcp add gmeter -- gmeter mcp
```

or, for a client with a JSON configuration, such as Claude Desktop:

```json
{
  "mcpServers": {
    "gmeter": { "command": "gmeter", "args": ["mcp"] }
  }
}
```

With Docker, use `"command": "docker"` and `"args": ["run", "-i", "--rm", "ghcr.io/optimm/gmeter", "mcp"]`. Inside a
container "loopback" is the container, not your machine, so to reach a service on your machine add
`"-allow", "host.docker.internal"` after `"mcp"` and use that name in the URLs (on Linux also pass
`--add-host=host.docker.internal:host-gateway` to `docker run`).

### The tools

| Tool | What it does |
|---|---|
| `plan_test` | Validates a proposed `load_test` and shows the scheduled traffic, duration, and remaining shared budget without sending test traffic. |
| `run_plan` | Executes a saved plan by ID and returns the same report as `load_test`. |
| `start_run` | Starts a planned test in the background and returns its run ID immediately. |
| `get_run` | Returns the run's state, progress, and final or partial result when available. |
| `explain_run` | Interprets a run's evidence and suggests what to check next. Supply a baseline to explain a regression. |
| `cancel_run` | Requests that an active run stop. Fetch its final state and partial report with `get_run`. |
| `load_test` | Sends a constant or shaped load (`rate` and `duration`, or `stages`) at an HTTP URL or a gRPC method (unary or streaming), or a [journey](journeys.md) scenario (`journey: {file: "name.yaml", rate: 5, duration: "10s"}`), and reports the result. |
| `find_capacity` | Finds the highest rate that meets a target such as `p99=50ms`, like `gmeter find`. |
| `check_slo` | Checks an SLO at the requested load and returns `met`, `missed`, or `inconclusive` with evidence. |
| `capture_regression_baseline` | Runs a reusable workload within explicit traffic caps and saves the usable trials under one name. |
| `plan_regression` | Checks the saved baseline, workload, trial count, target policy, and full batch budget without sending test traffic. |
| `check_regression` | Runs the same workload against a named baseline and returns one regression verdict with evidence from each trial. |
| `discover_openapi` | Inspects a supplied OpenAPI spec offline and lists operations, required inputs, authentication alternatives, and suggested selections. |
| `draft_openapi_suite` | Drafts a suite for selected OpenAPI operations, estimates its traffic and lists missing inputs. |
| `plan_suite_baselines` | Previews capture for every workload, checks the new baseline names and shows the combined cost without test traffic. |
| `capture_suite_baselines` | Runs a suite on a known-good deployment and publishes all its new baselines together once every trial is usable. |
| `plan_regression_suite` | Checks readiness for all workloads in a suite and previews their combined cost. |
| `check_regression_suite` | Runs a suite sequentially under one budget and reports both the overall verdict and each workload's result. |
| `compare_runs` | Compares matching workloads and returns `passed`, `regressed`, or `inconclusive` for corrected p99 and an optional error rate threshold. |
| `save_baseline` | Saves a run under a stable name for comparisons across server restarts. |
| `list_baselines` | Lists the saved baseline names with their source run IDs or trial counts. |
| `get_baseline_reference` | Reads the baseline name, source commit, and promotion time for an environment. |
| `get_suite_reference` | Reads an environment's promoted suite, including each check's baseline, the source commit, and the promotion time. |

A run's full report, with its latency histograms, can be read as the resource `gmeter://runs/{run_id}`. Start Gmeter
with `-run-dir DIR` to retain background reports across restarts, and `-baseline-dir DIR` to enable durable baselines. An agent can save
a completed run with `save_baseline`, find it later with `list_baselines`, then pass its name to `compare_runs` after
restarting Gmeter. Baseline files contain the saved run report and are created with owner-only permissions.

### Previewing and running a test

Call `plan_test` with the same arguments as `load_test`. It can resolve the target's hostname and
read a local journey file. It does not connect to the target. For gRPC, method availability and the
request's protobuf schema are checked when the run connects.

Read `ready`, `request_units`, `load_seconds`, and `budget`. When the workload fits the remaining
request and time budgets, the tool returns a `plan_id` even if all run slots are temporarily occupied.
Pass only that ID to `run_plan`. A plan lasts 10 minutes, is kept in memory on this server, and can be
started once. Plans retain the compiled journey and the supplied request settings. Planning does not
reserve capacity. The server checks the target policy and available budget again before starting.

### Reusing a regression check

Call `capture_regression_baseline` on a known-good deployment. Keep the baseline directory configured
with `-baseline-dir` across checks. Preview the candidate check with `plan_regression`. When it returns
`ready: true`, call `check_regression` with the same JSON payload and target URL. For example:

```json
{
  "baseline": "staging-release-1",
  "workload": {
    "url": "https://staging.example.com/api/health",
    "rate": 20,
    "duration": "10s",
    "workers": 4
  },
  "trials": 3,
  "max_request_units": 600,
  "max_load_duration": "30s",
  "threshold_pct": 20,
  "error_threshold_points": 0
}
```

For this example, the operator allows `staging.example.com` in the MCP server configuration.
Keep credentials in the client environment and inject them into the tool arguments if needed.
The request and duration caps apply to the whole batch. The shared server budget and target policy still
apply. Gmeter charges the full batch before starting the first trial and runs trials sequentially.
Scheduled duration excludes drain time. The preview reports the scheduled cost for the entire batch when it
can estimate it. It shows the current shared budget and lists any blockers in `reasons`. The preview may
resolve the target hostname. It sends no test traffic and reserves no budget. The live check revalidates the
setup and available budget when it starts.

Set `trials` to a count from 1 to 10. Omitting it or setting it to zero runs one trial. Existing single-run
baselines saved with `save_baseline` work with one trial. Capture saves a repeated baseline only when every
trial is usable.

The repeated check compares every candidate trial against every baseline trial. All comparisons must
pass for the batch to pass, or all must regress for it to return `regressed`. Mixed results, unusable
evidence, and interrupted batches return `inconclusive`. Each returned trial includes its run ID,
measured evidence, and the individual comparisons when checking a candidate. Use `check_regression`
for a named repeated baseline. `compare_runs` and `explain_run` compare individual reports.

A repeated check with trial reports and a regressed or inconclusive verdict includes `triage` with a
diagnosis and a suggested next step. Gmeter names a stage or journey step only when it had the largest
corrected p99 increase in every candidate-to-baseline comparison, with at least 100 samples on each side for that location.
The location includes the range of increases across those comparisons. If the generator fell behind
or the comparisons disagree, triage explains the uncertainty. Suite results include triage for each
workload that produced one.

Single-trial calls include the run ID and explanation at the top level. Trial reports are available as
`gmeter://runs/{run_id}` during the MCP session. Tool errors cover invalid input, preflight refusals
and failures before any report is available.

CI can capture a named baseline and check a candidate using the same JSON payload with
[`gmeter regression`](ci.md#run-the-agents-regression-check-in-ci).

### Using a promoted baseline

Use `gmeter baseline promote` to mark a saved known-good baseline as the reference for an environment.
An agent can look it up with `get_baseline_reference`, using `{"environment": "staging"}`.

For `plan_regression` and `check_regression`, replace the `baseline` field with `"environment": "staging"`.
Gmeter resolves that environment at the start of each call. The response records the resolved baseline,
the commit supplied during promotion, and when it was promoted in `baseline_reference`. To compare with
a fixed baseline across calls, pass its name directly. [Promotion command](ci.md#promote-a-known-good-baseline)

### Discovering operations in OpenAPI

Call `discover_openapi` with a `spec` string containing the OpenAPI 3.0 or 3.1 YAML or JSON, up to 1 MiB.
Use `offset` for the zero-based start of a page and `limit` for the number of operations to return.
The default limit is 50 and the maximum is 100. Use `next_offset` from the result to retrieve the next
page when present. `total` counts operations across all pages.

Review `operations` for methods, paths, draft support, deprecation, required input names, authentication
alternatives, and issues. `total` includes diagnostic rows for unresolved path references. Such rows
carry the path and issue, with no method or operation ID. `suggested_operations` contains up to ten
supported, non-deprecated GET or HEAD operation IDs from the page and favors operations that need no
request values or credentials. Review the selection and use the same `spec` and the chosen `operation_id`
values in `draft_openapi_suite`. Discovery is read-only and offline. References resolve only within the
supplied document.

### Drafting a workload suite from OpenAPI

Call `draft_openapi_suite` with the [draft settings](ci.md#draft-a-workload-suite-from-openapi) and a
`spec` string containing the OpenAPI 3.0 or 3.1 YAML or JSON. Choose up to ten GET or HEAD operation IDs,
supply an explicit staging base URL, and provide a `baseline` or `environment` and the required request
values for each operation. Provide all inputs listed in one `auth_alternatives` entry. Pass cookie inputs
in the operation's `headers.Cookie`, using the normal `name=value` format. Gmeter uses the supplied base
URL and reads the supplied document offline.

For example, given `{"suggested_operations":[{"operation_id":"search"}]}`, pass the same `spec` and add
the reviewed `search` selection and its draft settings.

```json
{
  "base_url": "https://staging.example.com/api",
  "operations": [{"operation_id": "search", "baseline": "search-release-1", "query": {"q": "coffee"}}]
}
```

Read `request_units` and `load_seconds` to see the estimated cost across the selected operations and trials.
If the response says `needs_input`, review each operation's `issues` and supply the missing values. A
`drafted` response includes a `suite` object. Review it, then use `plan_suite_baselines` for new baselines
or `plan_regression_suite` for existing baselines.

### Capturing a suite's baselines

Pass the [suite config](ci.md#gate-a-workload-suite) to `plan_suite_baselines`. Every check needs a distinct,
unused `baseline` name. Omit `environment` at both levels and omit top-level `expected_commit`. The preview returns
`ready` or `blocked`, the combined scheduled cost and any per-workload blockers. It sends no test traffic
and reserves no budget. When it returns `ready`, pass the same suite to `capture_suite_baselines` on a
known-good deployment with `-baseline-dir` configured.

Capture checks readiness and reserves the combined budget up front. It runs workloads in config order,
stops at the first unusable trial batch, and publishes all the baselines together once every batch is usable.
The result returns `captured` or `inconclusive` with each workload's outcome and available trial evidence.
`not_saved` means the workload produced usable evidence and the suite did not publish it. `not_run`
means the workload never started.
On the candidate deployment, use `plan_regression_suite` and then `check_regression_suite` with the same
suite. Keep the full private baseline directory available to both deployments, including hidden contents
such as `.workload-key` and `.transactions`.

### Running a workload suite

Pass the same [suite config](ci.md#gate-a-workload-suite) to `plan_regression_suite` and
`check_regression_suite`. Name each workload and give its `check` the same arguments as
`check_regression`. Each check has its own baseline, trial count, and thresholds.

Preview returns `ready` or `blocked` without sending traffic or reserving budget. A run starts only when
every workload passes preflight and the whole suite fits both its own caps and the server's shared budget.
Gmeter reserves the combined budget up front and runs workloads in config order. Every workload must pass
for the suite to pass. A confirmed regression fails the suite. Other unresolved results make it inconclusive.

### Using a promoted workload suite

An operator can approve the baselines from one complete capture transaction with
[`gmeter baseline promote -suite`](ci.md#promote-a-known-good-workload-suite). Use `get_suite_reference`
with `{"environment": "staging"}` to read the current reference without test traffic. The reference
includes the operator-supplied Git commit and the full check-to-baseline mapping. Workload settings and
request credentials stay in the caller's config.

For `plan_regression_suite` and `check_regression_suite`, set `"environment": "staging"` at the suite
level and omit `baseline` and `environment` from every check. Supply the entire promoted set by check
name in any order, with the usual workload, trial count, thresholds, and caps. Both tools report the
resolved `suite_reference`. To require the same operator-supplied SHA when checking the suite, set the
optional top-level `expected_commit` to `suite_reference.commit` from preflight or `commit` from lookup.
Re-captures of the same release may share that SHA.

### Running in the background

Pass the `plan_id` to `start_run` instead of `run_plan` to receive a `run_id` as soon as Gmeter
accepts the test. Both tools claim the plan once and charge the same shared budget. Poll
`get_run` by `run_id` for elapsed time and the latest live counters, sampled once per second.
The scheduled load window can end while requests are still finishing.

`cancel_run` moves an active run to `canceling` and signals it to stop. Poll until `canceled`
to retrieve the partial result, if the run made it past setup. Under normal completion the
state is `completed`; a test that could not run ends as `failed`. Canceled and interrupted
reports can be inspected, and Gmeter treats them as inconclusive in comparisons.

For stdio clients, Gmeter stops active tests when the connection closes. With `-run-dir DIR`,
use the same directory after reconnecting and call `get_run` with the original ID. Completed
background reports remain available. Tests stopped by shutdown show `interrupted`, with a
partial report if Gmeter managed to save one. A replacement server does not restart an
interrupted load test. Use a private directory for each running server. Without `-run-dir`,
run results are held in memory. Synchronous results can be kept across restarts with
`save_baseline`.

Every load report includes a `summary` in a sentence or two and a `verdict` of `ok`, `errors` or `generator_limited`, then the
counts, the statuses and errors, and the **corrected** latency (from when each request was due, what users saw) next to
the **service** latency (from when it was sent, what a closed-loop tester would report). `generator_limited` means
Gmeter could not keep time (timer lag p99 over 5ms), so the latencies describe the generator and not the
server; `generator_reason` says which signal fired. A generator that has run out of capacity without missing
timers is not caught and only gets the late-dispatch warning. The tool descriptions tell the agent to run it
again, lower, rather than conclude anything from it. `check_slo` and `find_capacity` do not pass such a run, for
the same reason `gmeter find` does not. Long calls send progress updates if the client asks for them.

### Explaining a run

Call `explain_run` with a `run_id`. Supply `baseline` and, optionally, the same thresholds as
`compare_runs` to include a regression diagnosis. The result contains a diagnosis, measured
evidence, and one suggested action. The tool reads existing reports and sends no traffic.

Timer lag measures when the scheduler woke up. Late dispatches count arrivals that the
scheduler reached after their due time. Where recorded, queue p99 measures delay until
send, and response wait p99 measures from the request being written to the first byte.
Slow replies can keep workers busy, so late dispatch or queueing alone does not establish
a cause. Missing phase measurements are omitted.

A regression diagnosis uses the same verdict as `compare_runs`. When corrected p99 regresses,
the tool can point to the matching journey step or stage with the largest absolute p99 increase.
It requires at least 100 latency samples on each side of that breakdown. A location is a place
to investigate. Partial, unfinished, or otherwise inconclusive reports return the evidence that
is available and explain what is missing.

### Reading an SLO result

Read `outcome` first. The compatibility field `pass` is true only for `met`. A `missed` outcome
means the delivered workload exceeded the latency or error limit. An `inconclusive` outcome means
the generator could not keep time, the run had missing or late starts, or the run lacked the samples
needed to judge the target. The `reasons` list explains the outcome, and `run` contains the original load report.

The `evidence` object gives the configured average rate, planned window, realized arrival count,
and starts within that window. Each start belongs to the stage where the arrival was due and must
occur before that stage ends. Workers can finish during drain without reducing the started rate.
For Poisson arrivals, the realized schedule determines the expected count. A journey counts starts
in sessions and measures corrected latency in journey steps. Evidence gives the requested quantile
as a fraction, its limit and observed value in milliseconds when samples exist, the sample count,
and the observed and allowed error rates. `error_count` and `error_denominator` show the counts behind
the rate. For requests, the error rate counts failed requests and bad statuses per scheduled request.
For journeys, it counts sessions with at least one failed step or bad status per scheduled session.

### Reading a comparison

Read `outcome` first. `passed` means corrected p99 stayed within `threshold_pct` (default 20%) and
the error rise stayed within `error_threshold_points` if configured. For example, set
`error_threshold_points: 0` to flag any increase, or `0.5` to allow a rise from 1% to 1.5%.
Error rates count failed requests for HTTP and gRPC and failed sessions for journeys. Omitting
the error threshold still reports the change.

`regressed` means at least one configured threshold was exceeded on comparable runs. A measured
error regression can be conclusive even when failures leave too few latency samples.
`inconclusive` means Gmeter could not verify workload identity, a generator was limited, arrivals
were dropped, or it lacked evidence to decide the outcome. A late-dispatch warning alone is
advisory. The compatibility field `regressed` and the optional `errors_regressed` are raw numerical
checks. Read `outcome` and `reasons` when making decisions.

New MCP runs carry a keyed workload fingerprint of the target, request settings, load profile,
and, for journeys, the scenario file and loaded CSV rows. Changes to these inputs make the
comparison inconclusive. Reports show the target origin and store the fingerprint instead of
raw paths, query strings, credentials, headers, or request bodies. The server keeps the key in
`-baseline-dir` so it can compare across restarts. Keep that directory private and keep its
`.workload-key` with the baselines. Older baselines that lack a fingerprint remain readable;
capture a new named baseline to get a conclusive comparison.

### What the agent may do

An agent that can send load is not the owner of what it sends it to, so the server starts closed:

- **Targets.** Only loopback (`localhost`, `127.0.0.0/8`, `::1`) unless you allow more with `-allow`: a host name,
  `*.example.com` for subdomains, an IP, a CIDR range such as `10.0.0.0/8`, or `*` for any host. The flag can be
  repeated or take a comma-separated list. A name is resolved first, so a name that points at a forbidden address is
  refused like the address. Cloud metadata addresses (`169.254.0.0/16`, `fd00:ec2::254`, `metadata.google.internal`)
  are refused whatever you allow.
- **Load.** At most `-max-rate` requests per second (default 1000), `-max-duration` per run or per trial of a search
  (default 2m) and `-max-workers` in flight (default 200). A search never goes above `-max-rate`.
- **Shared budget.** All load tools draw from `-max-total-requests` (default 1,000,000 request units)
  and `-max-total-duration` (default 30m of scheduled load). The budgets reset on server restart.
  `-max-concurrent-runs` (default 1) limits active load calls. Each capacity search or regression batch
  holds one slot until its trials finish. Each admission charges the full schedule up front, including a
  canceled run. A capacity search charges each warmup and measurement together before the trial
  starts, including confirmation trials. If it runs out partway through, the result sets
  `incomplete` and `stop_reason`.
- **Budget units.** One scheduled HTTP request counts as one unit. A journey session counts one
  unit per step, and a gRPC call counts at least one unit or the configured outbound messages per
  stream, whichever is greater. These are scheduled load units. They exclude protocol setup,
  transport retries, and time spent draining.
- **One request.** `-max-timeout` (default 1m) bounds the `timeout` an agent may ask for. `-max-stream-messages`
  (default 100) bounds `send_messages` and `recv_messages` **each**: a gRPC stream is one scheduled request but can
  carry many messages, so the message cap is separate from the rate cap. A call with 100 messages at 10 streams/s
  sends 1000 messages/s on the wire even though the rate cap says 10/s.
- **Journeys.** A journey's effective request rate is the session rate times the scenario's steps and must fit
  `-max-rate`; POST/PUT/PATCH/DELETE steps are refused unless the operator enabled `Policy.AllowWriteScenarios`;
  the scenario file is capped at 1MB and 100 steps, its feeds at 10,000 rows and 100 columns, a rendered
  path/header/body at 64KB, and an extracted value at 4KB. A stalled session cannot hold a worker forever: the
  per-request timeout applies to every step. Extracted values never appear in tool output or stored reports.
- **Refusals say how to change them.** A refused call names the flag, and the server's instructions tell the agent to
  ask you instead of working around it.

```
claude mcp add gmeter -- gmeter mcp -allow staging.example.com -max-rate 500 \
  -max-timeout 30s -max-stream-messages 20
```

For journeys, add `-scenario-dir DIR` (a directory of named scenario files,
see [journeys](journeys.md)); `load_test` then accepts the `journey` input.

To keep named baselines between client sessions, configure a directory when starting Gmeter:

```json
{
  "mcpServers": {
    "gmeter": { "command": "gmeter", "args": ["mcp", "-baseline-dir", "/path/to/gmeter-baselines"] }
  }
}
```

After a run, call `save_baseline` with its `run_id` and a name such as `main`. A name can be saved once. Use a new
name for a later baseline, then compare the two names with `compare_runs`.

The policy in force is printed to stderr when the server starts. Stdout carries only the protocol.

### What it leaves out

- Replaying a traffic log and mutual TLS are not offered as tools yet, and neither is a gRPC descriptor set: gRPC
  schemas come from server reflection.
- The headers and body an agent passes are sent as given. Gmeter does not record them in a run's report, but they are in
  the agent's own context, so do not give an agent a credential you would not give its transcript.
