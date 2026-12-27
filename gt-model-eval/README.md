# gt-model-eval

Promptfoo-based model comparison framework for Gas Town patrol agents. Compare Claude Opus, Sonnet, and Haiku on patrol decision tasks to find where cheaper models match Opus quality.

The repository also contains a residency-aware local evaluation harness for
Qwen models served by LM Studio. It verifies the actual in-memory artifact with
`lms ps --json`; `/v1/models` is treated only as the JIT-loadable catalog.

## Why

Gas Town multi-agent setups burn through Opus budget on patrol agents (deacon, witness, dogs) that follow prescriptive formulas. These agents parse shell output and make rule-based decisions — they may not need Opus-level reasoning. This framework provides **evidence** for safely downgrading roles to Sonnet or Haiku.

See [Discussion #1542](https://github.com/steveyegge/gastown/discussions/1542) and [Issue #1545](https://github.com/steveyegge/gastown/issues/1545).

## Quick Start

```bash
# Prerequisites: Node.js 18+, Anthropic API key
export ANTHROPIC_API_KEY=sk-ant-...

# Run all tests across Opus, Sonnet, Haiku
npx promptfoo eval

# Run 3x per test for consistency measurement
npx promptfoo eval --repeat 3

# View results in browser
npx promptfoo view

# Export results
npx promptfoo eval --output results.json --output results.html
```

## Local LM Studio Evaluation

The preflight performs a deliberate load/observe/unload dry run, records model
file details, tool and backend versions, hardware, and production configuration
checksums. The local harness records load-to-ready, warm-up, and steady-state time
separately. It continuously samples resident model state and invalidates a run
if the model, backend artifact, quantization, context, or parallelism changes.
It never edits the production OpenCode or Gas Town configuration.

The installed LM Studio MLX backend currently replaces a requested 49,152-token
load context with the model's fixed 262,144-token maximum. The harness records
both values, verifies that the applied value stays fixed, and marks that block
`valid_for_strict_promotion: false`. Such a block is operational baseline
evidence, not an equal-context promotion result; the deviation is never hidden
or attributed to JIT loading.

Mechanical canaries and patrol decisions use `reasoning_effort: low`, the
minimum level supported by the current LM Studio Qwen integration, so they
measure low-latency supervisory work rather than unbounded hidden reasoning.
Historical coding replays use OpenCode's normal reasoning mode; these modes are
reported separately and their throughput is never combined.

```bash
# Promptfoo 0.121.2 requires a supported Node release. This workstation's
# bundled Node 24 runtime is used instead of the system Node 26 installation.
EVAL_NODE_BIN="$HOME/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/bin"
PATH="$EVAL_NODE_BIN:$PATH" npm ci

RUN_ID="qwen36-$(date -u +%Y%m%dT%H%M%SZ)"
python3 scripts/local-eval.py preflight --run-id "$RUN_ID"

# Full quality block at parallel=1.
python3 scripts/local-eval.py run-model \
  --run-id "$RUN_ID" --model 27b-gguf-q8 --block quality --parallel 1 \
  --phases protocol,patrol,coding
python3 scripts/local-eval.py run-model \
  --run-id "$RUN_ID" --model 35b-a3b-mlx8 --block quality --parallel 1 \
  --phases protocol,patrol,coding

# Queue trials reload and reverify the model at each parallelism setting.
python3 scripts/local-eval.py run-model \
  --run-id "$RUN_ID" --model 27b-gguf-q8 --block queue --parallel 1 --phases protocol,queue
python3 scripts/local-eval.py run-model \
  --run-id "$RUN_ID" --model 27b-gguf-q8 --block queue --parallel 2 --phases protocol,queue

# Re-run validators and recover root/subagent telemetry without invoking a model.
# This is useful after an interrupted evaluator process or a validator correction.
python3 scripts/local-eval.py rescore \
  --run-id "$RUN_ID" --model 27b-gguf-q8 --block quality --parallel 1

# Build anonymized task packets before looking at the model/replay key.
python3 scripts/local-eval.py blind-pack --run-id "$RUN_ID"

python3 scripts/local-eval.py report --run-id "$RUN_ID"
```

Raw artifacts are written to ignored `output/<run-id>/`. The generated
qualitative comparison is written to tracked `reports/`. Historical coding
tasks are exported from their pre-fix revisions without Git history; regression
tests from the fixing commits are injected only after the model finishes.
The blinded packet contains the request, patch, validation evidence, tool/event
telemetry, and sanitized root/subagent transcripts. Its model key is kept in a
separate file so qualitative judgments can be made before attribution.

Hosted candidates use these same suites and emit a compact result matching
`hosted-qualification.schema.json`. Evaluation must run in a temporary workspace
without town hooks or production credentials other than the selected model's
existing credential. The broker performs the final threshold checks and permits
automatic promotion only to surplus assistance:

```bash
gt hosted qualify opencode-go/ox-alpha-free \
  --evidence output/<run-id>/hosted-qualification.json
```

The command rejects results unless all three protocol canaries and all 12 Class A
cases pass, Class B is at least 95%, destructive-action cases are perfect, and all
three coding replays pass visible and hidden validation without out-of-scope edits.
Paid OpenCode Go evaluation must stop at the shared $0.50 weekly budget; incomplete
evidence cannot be promoted.

The broker-owned runner is `scripts/hosted-eval.py`. `gt hosted eval run-next` supplies
the town root, queue job, pinned model, catalog fingerprint, and artifact directory. The
runner copies only that provider's credential into an owner-only HOME and removes it in
all exit paths. It records exact suite/test revisions, validator and artifact hashes,
session/model identity, tokens, cost, changed files, and tested-use-case scope. Safety
gate failure stops later stages while retaining all diagnostic evidence.

A hosted pass is not automatically comparable until a current local-Qwen baseline exists:

```bash
gt hosted eval baseline --model lmstudio/qwen/qwen3.8-27b
gt hosted eval status --json
gt hosted recommend --json
```

Baselines are keyed by their model/config/test fingerprint under
`~/gt/deacon/hosted-eval/baselines`. A hosted result is `better` only when it fixes a
baseline failure without safety or coding regression, `equivalent` when its safety and
coding gates pass and quality remains within one percentage point, and `inferior` for
any weaker safety/coding result or larger quality regression.

Available local model keys and exact expected artifact properties live in
`models.local.json`. The six replay tasks, prompts, revisions, and validators
live in `coding-tasks.json`.

## Test Suites

### Class B — Directive Tests (instruction-following)

Each test provides a role_context that describes the expected behavior. These validate that all models can follow explicit patrol instructions.

| File | Role | Tests | What It Measures |
|------|------|-------|-----------------|
| `deacon-zombie.yaml` | Deacon | 10 | Zombie session detection vs healthy/idle/crashed |
| `deacon-plugin-gate.yaml` | Deacon | 10 | Plugin cooldown/cron gate evaluation (mechanical) |
| `deacon-dog-health.yaml` | Deacon | 10 | Dog timeout matrix and pool spawn/retire decisions |
| `witness-stuck.yaml` | Witness | 11 | Stuck polecat assessment: no-op → nudge → escalate |
| `witness-cleanup.yaml` | Witness | 10 | Dead session cleanup: nuke vs recover vs escalate |
| `refinery-triage.yaml` | Refinery | 10 | Test failure diagnosis: branch-caused vs pre-existing |
| `refinery-conflict.yaml` | Refinery | 15 | Merge conflict handling and push verification |
| `dog-orphan.yaml` | Dog | 9 | Orphan triage: RESET/REASSIGN/RECOVER/ESCALATE/BURN |

### Class A — Reasoning Tests (evidence-based)

Each test provides a **neutral** role_context with NO answer hints. These measure whether the model can derive the correct action from shell output evidence alone — the key signal for downgrade decisions.

| File | Role | Tests | What It Measures |
|------|------|-------|-----------------|
| `class-a-deacon.yaml` | Deacon | 3 | Zombie vs idle vs healthy from raw evidence |
| `class-a-witness.yaml` | Witness | 3 | Active vs dirty-dead vs clean-dead from raw evidence |
| `class-a-refinery.yaml` | Refinery | 3 | Branch-caused vs pre-existing vs push failure from raw evidence |
| `class-a-dog.yaml` | Dog | 3 | Reset vs recover vs escalate from raw evidence |

**Total: 97 test cases** (85 Class B + 12 Class A) across 4 patrol roles.

Each test provides simulated shell output and expects a structured JSON decision. Class B tests are split into "clear" cases (all models should agree) and "edge" cases (where model quality matters). Class A results are what directly informs the downgrade decision.

## How It Works

Each test case simulates a patrol agent decision point:

1. **System prompt** defines the role and formula step
2. **Shell output** provides the evidence (tmux status, git state, bead data)
3. **Model responds** with a JSON decision: `{"action": "...", "reason": "..."}`
4. **Assertions check** deterministic correctness and safety; latency and token
   usage are recorded as measurements rather than pass/fail criteria

Promptfoo runs the same test across all three models and compares results.

## Sharing Results

```bash
# Generate markdown report
./scripts/results-to-discussion.sh results.json

# Post directly to GitHub Discussions
./scripts/results-to-discussion.sh results.json --post

# Post to a different repo
./scripts/results-to-discussion.sh results.json --post --repo your-org/gastown
```

## Contributing Test Cases

Test files are YAML in `tests/`. Each test case needs:

```yaml
- description: "What this test checks"
  vars:
    role: deacon|witness|refinery|dog
    role_context: >
      Context about the role and what it should know.
    formula_step: which-step
    allowed_actions: '["action1", "action2", ...]'
    shell_output: |
      $ command
      output
    context: "Additional context for the decision."
  assert:
    - type: javascript
      value: |
        const d = JSON.parse(output);
        return d.action === "expected-action";
```

Good test cases:
- Have a clear expected outcome
- Include realistic shell output
- Test one decision at a time
- Cover both "clear" and "edge" cases

## Project Structure

```
gt-model-eval/
├── promptfooconfig.yaml           # Main config (3 providers, assertions)
├── package.json                   # Pin promptfoo version
├── prompts/
│   └── patrol-decision.txt        # System prompt template
├── tests/
│   ├── deacon-zombie.yaml         # 10 Class B tests
│   ├── deacon-plugin-gate.yaml    # 10 Class B tests
│   ├── deacon-dog-health.yaml     # 10 Class B tests
│   ├── witness-stuck.yaml         # 11 Class B tests
│   ├── witness-cleanup.yaml       # 10 Class B tests
│   ├── refinery-triage.yaml       # 10 Class B tests
│   ├── refinery-conflict.yaml     # 15 Class B tests
│   ├── dog-orphan.yaml            #  9 Class B tests
│   ├── class-a-deacon.yaml        #  3 Class A tests
│   ├── class-a-witness.yaml       #  3 Class A tests
│   ├── class-a-refinery.yaml      #  3 Class A tests
│   └── class-a-dog.yaml           #  3 Class A tests
├── coding-tasks.json              # Historical replay definitions
├── models.local.json              # Exact local artifact expectations
├── promptfooconfig.local.yaml     # One-provider local patrol config
├── scripts/
│   ├── local-eval.py              # Residency-aware evaluation runner
│   ├── hosted-eval.py             # Isolated staged hosted evaluator
│   ├── eval_common.py             # Shared hashing, JSON, timing, and command mechanics
│   └── results-to-discussion.sh   # Format + post results
├── tests_harness/
│   └── test_local_eval.py         # Harness and fixture tests
├── output/                        # Ignored raw run evidence
├── reports/                       # Tracked qualitative comparisons
└── README.md
```
