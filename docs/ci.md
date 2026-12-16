# Gmeter in GitHub Actions

Back to the [README](../README.md).

The repository root is a composite action, so a published tag can be used as `uses: optimm/Gmeter@vX.Y.Z`. It runs
Gmeter, writes the result to the job summary, uploads the JSON report as an artifact, and fails the step when a
gate is missed.

## Choose a mode

| Mode | Set | Command the action runs | Step fails when |
|---|---|---|---|
| Report | only `url` | `gmeter <args> -json <output> <url>` | the run cannot complete |
| SLO gate | `slo` | `gmeter find -slo <slo> <find-args> -json <output> <url>` | no rate meets the target, the generator could not keep time, or the search was interrupted |
| Diff gate | `baseline` | report mode, then `gmeter diff <thresholds> <baseline> <output>` | p99, errors or a replay endpoint regressed beyond the thresholds given |
| Regression gate | `regression-config` and `baseline-dir` | `gmeter regression -config <file> -baseline-dir <dir> -json <output>` | the check regressed, was inconclusive, or failed to run |

`slo` and `baseline` are mutually exclusive. A plain `gmeter` run reports warnings but exits 0; use `slo` when a
latency target should fail the build. `gmeter diff` only gates on the thresholds you pass: no threshold means it
prints the comparison and still exits 0.

Regression gate mode reads the URL, workload, trial count, and thresholds from its JSON config. Use
`regression-config` and `baseline-dir` together. Leave the report, SLO, and diff inputs empty.

## Inputs

| Input | Default | Meaning |
|---|---|---|
| `url` | empty | Required in report, SLO, and diff modes. Regression mode reads the URL from its config. |
| `args` | empty | Extra flags for report or diff mode, written before the URL, e.g. `-rate 200 -duration 30s -H 'X-Env: staging'`. Do not include the URL or `-json`; the action adds `-json` last. |
| `slo` | empty | A target such as `p99=50ms` or `p99.9=200ms`. Switches to `gmeter find`. |
| `find-args` | empty | Extra flags for `gmeter find`, e.g. `-start 100 -max 2000 -trial 5s -confirm 1`. The action adds `-slo` and `-json`. |
| `baseline` | empty | Path to an earlier JSON summary. Switches on the `gmeter diff` gate. |
| `threshold` | empty | Percent by which corrected p99 may rise before `gmeter diff` fails, e.g. `10`. |
| `error-threshold` | empty | Percentage points by which the error rate may rise before it fails. |
| `endpoint-threshold` | empty | Percent by which a replay endpoint's p99 may rise before it fails; needs replay runs with an endpoint breakdown. |
| `regression-config` | empty | Path to the [regression JSON config](mcp.md#reusing-a-regression-check). Selects regression gate mode. |
| `regression-suite` | `false` | Set to `true` when `regression-config` is a suite. |
| `baseline-dir` | empty | Private directory containing the saved baselines and accompanying hidden files. Required in regression gate mode. |
| `allow` | empty | Comma-separated list of approved hosts or ranges outside loopback for regression gate mode. |
| `scenario-dir` | empty | Directory of named journey scenarios referenced by the regression config. |
| `output` | `gmeter-report.json` | Path to the JSON report or verdict to write and upload. Keep it outside the baseline directory. |
| `artifact-name` | `gmeter-report` | Name of the uploaded artifact. Give each action call in one job a different name. |

`args` and `find-args` are evaluated by bash, so quote values with spaces as you would in a shell. They are workflow
code, not data from an untrusted source.

### Output

The action exposes `json-path`, the absolute path where it writes the JSON report. Regression gate mode also
exposes `regression-outcome` as `passed`, `regressed`, `inconclusive`, or `error` when the check runs.

## Examples

Fail a build when the service no longer holds `p99=50ms`:

```yaml
jobs:
  slo:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: optimm/Gmeter@vX.Y.Z # the tag that contains action.yml
        with:
          url: https://staging.example.com/api
          slo: p99=50ms
          find-args: -start 100 -max 2000 -trial 5s -warmup 1s -confirm 1
```

Compare a candidate against a baseline saved earlier in the same job. Keep the load profile identical: `gmeter diff`
prints a note when the runs were not like-for-like, but a threshold still compares their p99s.

```yaml
jobs:
  diff:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: optimm/Gmeter@vX.Y.Z
        id: before
        with:
          url: https://staging.example.com/api
          args: -rate 200 -duration 30s -workers 50
          output: baseline.json
          artifact-name: gmeter-baseline
      - uses: optimm/Gmeter@vX.Y.Z
        with:
          url: https://staging.example.com/api
          args: -rate 200 -duration 30s -workers 50
          baseline: baseline.json
          threshold: 10
          error-threshold: 0.5
          output: candidate.json
          artifact-name: gmeter-candidate
```

The checked-in [load-test workflow](../.github/workflows/load-test.yml) runs both examples with `uses: ./`, which is
handy while developing the action.

## How Gmeter is installed

For `uses: optimm/Gmeter@vX.Y.Z`, the action reads the pinned ref and downloads the release archive matching the
runner's OS and architecture: `gmeter_<version>_<os>_<arch>.tar.gz`, or `.zip` on Windows, as built by GoReleaser.
It puts the binary on `PATH` for the later steps. On Windows it uses `gmeter.exe`.

When there is no released archive for that ref — for a local `uses: ./`, a branch, a SHA, or a tag whose release is
not published yet — the action falls back to `actions/setup-go` with the action's own `go.mod` and builds
`./cmd/gmeter` from the checked-out action source. That makes a local action work without a prior release and keeps a
tagged action reproducible.

The summary step runs even if the gate fails. Regression gate mode uploads a verdict for passes, regressions,
and inconclusive results. If the command fails before it writes a verdict, this mode skips the upload.

## Reading the summary

The job summary shows the mode, the JSON path, the artifact name, and the run's text report in a collapsible block.
In diff mode a second block contains the comparison, including the `REGRESSION` or `ok` line from `gmeter diff`.
Regression mode shows the verdict in the summary and includes per-trial evidence in the JSON artifact.
[Reading the report](reading-the-report.md#reading-the-generator-line) explains the generator line: if it says
`generator.limited`, an SLO gate will not pass the run, because the numbers may describe the generator rather than the
server. [Comparing runs](comparing-runs.md) explains what `gmeter diff` checks and how its thresholds are measured.

## Run the agent's regression check in CI

`gmeter regression` accepts the same [JSON payload as the MCP regression tool](mcp.md#reusing-a-regression-check).
On the known-good deployment, capture the baseline named in the config:

```sh
gmeter regression -capture-baseline -config regression.json -baseline-dir "$GMETER_BASELINES" \
  -allow staging.example.com -json baseline-capture.json
```

Capture saves a new baseline only if every trial completes with usable corrected latency, no dropped arrivals,
a generator that stayed within its measured limits, and no failed requests or journey sessions. Use a fresh
name for each baseline. Gmeter refuses an existing name before the test starts. For a single trial, you
can also use a baseline saved with MCP's `save_baseline`.

Make the same baseline directory available to the candidate job, including its private `.workload-key`.
Preserve owner-only permissions on the key. Keep the workload settings and URL identical across deployments.
To preview the gate from a shell step, use the same config and target policy as the live check:

```sh
gmeter regression -preflight -config regression.json -baseline-dir "$GMETER_BASELINES" \
  -allow staging.example.com
```

Preflight sends no test traffic. It prints JSON with `ready`, any blocking reasons, and the full batch cost
when estimated. It exits 0 for ready, 3 for blocked, and 2 for command errors.

After the candidate is deployed and the baseline directory is available, add this step to the pull request job:

```yaml
- name: Gate on repeated load tests
  uses: optimm/Gmeter@vX.Y.Z # a tag that includes regression gate mode
  with:
    regression-config: ci/regression.json
    baseline-dir: ${{ runner.temp }}/gmeter-baselines
    allow: staging.example.com
    output: regression-result.json
    artifact-name: gmeter-regression
```

The action succeeds only on `passed`. It uploads the verdict file even when the check finds a regression
or returns inconclusive. The artifact contains the verdict and evidence. Keep the baseline directory and
workload key private.

You can also invoke the same check from a shell step:

```sh
gmeter regression -config regression.json -baseline-dir "$GMETER_BASELINES" \
  -allow staging.example.com -json regression-result.json
```

Set the action's `allow` input or use the CLI's `-allow` for an approved target outside loopback. For a named
journey, set `scenario-dir` or pass `-scenario-dir`.
Set `trials` in the JSON config to run the same workload repeatedly. Use the same count for capture and check.
`max_request_units` and `max_load_duration` cover all trials in one invocation. Gmeter checks the full cost
against those caps and the operator's limits before sending traffic. Keep any credentials out of checked-in
config and inject them into the payload in CI.

| Exit code | Meaning |
|---|---|
| 0 | The gate passed, capture saved the baselines, or a preview is ready. |
| 1 | Regressed. Every comparison exceeded a configured threshold. |
| 2 | Command error, such as invalid config, an output error, or an existing baseline name during single-workload capture. |
| 3 | Blocked preview or inconclusive run. The result includes the blockers or explains why the evidence could not support a verdict or a new baseline. |

The command writes JSON to stdout by default. Use `-json` to write a CI artifact outside the baseline directory.
Capture returns `outcome: "captured"` with the new baseline's identity or `outcome: "inconclusive"` with the reasons
it was rejected. Repeated checks include evidence for each trial and its comparison against each baseline trial.
Single-trial results include measured evidence and a suggested next step.
Command errors are reported on stderr. If writing the capture result fails, the baselines may already have been saved.

### Promote a known-good baseline

After capturing a baseline on a known-good deployment, record it as the reference for an environment:

```sh
gmeter baseline promote -baseline-dir "$GMETER_BASELINES" \
  -environment staging -baseline staging-release-1 -commit "$KNOWN_GOOD_SHA"
gmeter baseline show -baseline-dir "$GMETER_BASELINES" -environment staging
```

Set `KNOWN_GOOD_SHA` to the full commit ID of the deployment that produced the baseline. Promotion updates the
environment's reference and preserves the saved baselines. Gmeter requires usable trials and records the source
commit you supply.

In the candidate's regression JSON, replace `"baseline": "staging-release-1"` with `"environment": "staging"`.
Use that config for the CLI or the GitHub Action. It resolves the current reference and includes the baseline and
source commit in the verdict. Keep the full private baseline directory, including its `.refs` directory and
`.workload-key`, available to the candidate job.

### Discover operations in OpenAPI

Use `discover-openapi` to inspect a local OpenAPI 3.0 or 3.1 YAML or JSON document up to 1 MiB.

```sh
gmeter discover-openapi -openapi openapi.yaml
gmeter discover-openapi -openapi openapi.yaml -offset 50 -limit 50
```

The JSON contains `total`, an `operations` page, and up to ten `suggested_operations` from that page.
Each operation reports its ID, method, path, draft support, deprecation, required request input names,
authentication alternatives, and issues. An unresolved path reference adds a diagnostic row to the
page and to `total`, with its path and issue and no method or operation ID. Suggestions favor supported,
non-deprecated GET and HEAD operations that need no request values or credentials. Review the suggestions
and operation details, then copy selected `operation_id` values into the draft settings below. For
example, this suggestion corresponds to the `search` entry in `draft.json`.

```json
{"suggested_operations":[{"operation_id":"search"}]}
```

Pagination starts at offset zero, with 50 operations per page by default and a maximum of 100.
Pass the returned `next_offset` as `-offset` for the next page when that field is present.
A successful discovery exits with status 0, including pages with no suggestions. Invalid input exits
with status 2. Discovery runs offline and returns names and requirements without spec examples or
defaults as request values.

### Draft a workload suite from OpenAPI

Select up to ten GET or HEAD operations by their `operationId` from a local OpenAPI 3.0 or 3.1 document.
In `draft.json`, supply an explicit staging base URL with any path prefix, a `baseline` or `environment`
for each selected operation, and the required path, query, header, or authentication values.

```json
{
  "base_url": "https://staging.example.com/api",
  "operations": [
    {"operation_id": "search", "baseline": "search-release-1", "query": {"q": "coffee"}},
    {"operation_id": "getProduct", "baseline": "product-release-1", "path": {"id": "test-product"}}
  ],
  "trials": 2
}
```

Inspect the draft and its estimated request count and scheduled time. Once the draft is complete, export
its suite config. For new baselines, use the [suite capture preview](#gate-a-workload-suite).

```sh
gmeter draft-suite -openapi openapi.yaml -config draft.json
gmeter draft-suite -openapi openapi.yaml -config draft.json -suite-only > suite.json
```

The default profile is five requests per second for two seconds with one worker and one trial per
operation. Set `rate`, `duration`, `workers` or `trials` in the draft settings to override it.
Gmeter sets each check's caps and the suite caps from the schedule. For suite capture, set a new,
distinct `baseline` name on every operation.

The draft accepts scalar path and query values and request headers. Provide all inputs listed in one
of the operation's `auth_alternatives`. Supply cookie inputs in `headers.Cookie`, using the normal
`name=value` format. The draft flags missing required parameters and authentication inputs. Keep any
draft settings or output containing test credentials private, since those values are included in the
generated workload. Drafting runs offline. It ignores spec server URLs and resolves
references only to supported local components in the same document. Drafting supports standard scalar
parameter serialization and reads documents up to 1 MiB.

If an operation needs input, the command exits with status 3 and lists the issues. With `-suite-only`,
issues go to stderr and stdout stays empty.

### Gate a workload suite

Use a [draft from your OpenAPI spec](#draft-a-workload-suite-from-openapi) or write a suite config by hand.

A suite runs one to ten named workloads in order. The suite caps cover every workload and all of its trials.
Keep the same workload settings when capturing baselines on the known-good deployment and checking the candidate.
For example, save the following config as `suite.json`.

```json
{
  "max_request_units": 80,
  "max_load_duration": "8s",
  "checks": [
    {
      "name": "search",
      "check": {
        "baseline": "search-release-1",
        "workload": {"url": "https://staging.example.com/search", "rate": 10, "duration": "2s", "workers": 2},
        "trials": 2,
        "max_request_units": 40,
        "max_load_duration": "4s",
        "error_threshold_points": 0
      }
    },
    {
      "name": "checkout",
      "check": {
        "baseline": "checkout-release-1",
        "workload": {"url": "https://staging.example.com/checkout", "rate": 10, "duration": "2s", "workers": 2},
        "trials": 2,
        "max_request_units": 40,
        "max_load_duration": "4s",
        "error_threshold_points": 0
      }
    }
  ]
}
```

On the known-good deployment, preview the capture, then run it once the preview reports `ready`.

```sh
gmeter regression -suite -capture-baseline -preflight -config suite.json \
  -baseline-dir "$GMETER_BASELINES" -allow staging.example.com
gmeter regression -suite -capture-baseline -config suite.json \
  -baseline-dir "$GMETER_BASELINES" -allow staging.example.com -json suite-capture.json
```

For capture, give every check a unique, unused `baseline` name, omit `environment` at both levels, and
omit top-level `expected_commit`. The preview reports `ready` or `blocked` with the combined scheduled cost and any
per-workload blockers, without sending test traffic or reserving budget. Capture checks readiness again,
charges the full scheduled cost against the shared budget, and runs workloads in config order.
It stops when a workload's trial batch cannot be used and publishes the baselines together once every
batch is usable. The result reports `captured` or `inconclusive`, with the outcomes and available evidence
for each workload.
If a name is repeated in the suite or already exists, preview reports `blocked` and capture reports
`inconclusive`, both with exit code 3.

Back up or transfer the entire private baseline directory, including hidden contents such as `.workload-key`,
`.transactions`, and `.refs` when present. Use a Gmeter release that supports suite capture to read the new
baselines. That release also reads baseline files saved by earlier versions.

On the candidate deployment, preview the checks, then run the suite once the preview reports `ready`.

```sh
gmeter regression -suite -preflight -config suite.json -baseline-dir "$GMETER_BASELINES" \
  -allow staging.example.com
gmeter regression -suite -config suite.json -baseline-dir "$GMETER_BASELINES" \
  -allow staging.example.com -json suite-verdict.json
```

To run the same suite in a pull request job after deploying the candidate, use the action.

```yaml
- name: Run the performance suite
  uses: optimm/Gmeter@vX.Y.Z # a tag that includes workload suites
  with:
    regression-config: suite.json
    regression-suite: "true"
    baseline-dir: ${{ runner.temp }}/gmeter-baselines
    allow: staging.example.com
    output: suite-verdict.json
    artifact-name: gmeter-suite
```

The JSON verdict includes the overall outcome and each workload's result. The gate passes when all
workloads pass. Any confirmed regression makes the suite regress. Preflight blockers or unresolved
workloads yield an inconclusive result if there is no confirmed regression. A blocked preflight stops
the entire suite before sending any requests.

### Promote a known-good workload suite

After a successful [suite capture](#gate-a-workload-suite), an operator can approve its full set of baselines
for an environment. Pass the capture config with the explicit `baseline` name on each check. All of the
named baselines must come from one complete capture transaction. A one-check suite can use a transaction
that saved one baseline.

```sh
gmeter baseline promote -suite -config suite.json -environment staging \
  -commit "$KNOWN_GOOD_SHA" -baseline-dir "$GMETER_BASELINES" -allow staging.example.com
gmeter baseline show -suite -environment staging -baseline-dir "$GMETER_BASELINES"
```

Set `KNOWN_GOOD_SHA` to the full Git commit ID of the known-good deployment. The operator supplies this
value. Promotion checks workload fingerprints, matching trial counts, trial evidence, target policy,
and the check and suite caps without sending test traffic. Use the same policy flags and, for journeys,
the same `-scenario-dir` as for regression preflight. Gmeter publishes the entire reference atomically
as one file under `.refs/suites`, separate from the single-baseline references under `.refs`. The file
contains the environment, commit, promotion time, and check-to-baseline mapping. Workload settings and
request credentials are supplied by the caller and are absent from the reference.

To use the approved suite for a candidate, remove `baseline` and `environment` from each check and set
`"environment": "staging"` at the top level. Keep supplying the full set of check names and their
workloads, trial counts, thresholds, and caps. Baselines are matched by name regardless of check order.
An optional top-level `expected_commit` requires the operator-supplied full SHA to match at both
preflight and execution. Re-captures of the same release may share that SHA. For example, with `jq`
installed, generate a config pinned to the promoted commit.

```sh
jq --arg commit "$KNOWN_GOOD_SHA" '
  .environment = "staging" | .expected_commit = $commit |
  del(.checks[].check.baseline, .checks[].check.environment)
' suite.json > suite-gate.json
gmeter regression -suite -preflight -config suite-gate.json -baseline-dir "$GMETER_BASELINES" \
  -allow staging.example.com
gmeter regression -suite -config suite-gate.json -baseline-dir "$GMETER_BASELINES" \
  -allow staging.example.com -json suite-verdict.json
```

Use `suite-gate.json` as `regression-config` with `regression-suite: "true"` in the GitHub Action.
The preflight and verdict include the resolved `suite_reference` so you can see which baselines were used.

### Verify the regression gate on GitHub

In GitHub Actions, open the `load-test` workflow and run it with **regression-smoke** enabled. It uses a
loopback fixture with a passing search workload and a deliberately regressing checkout workload.
The gate job should fail. The separate verification job should pass after downloading the verdict
artifact and checking the overall and per-workload outcomes.
