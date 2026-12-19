# Using Workload Generator

### Prerequisites

Our workload generator expects prompt collection files that follow one of the two data schemas:
* .jsonl file with plain prompts collection **(the "completion" field is optional)**
```
{"prompt": XXX, "completion": AAA}
{"prompt": YYY, "completion": AAA}
{"prompt": ZZZ, "completion": AAA}
...
```
* .jsonl file with sessioned prompts collection **(the "completions" field is optional)**
```
{"session_id": 0, "prompts": ["prompt 1", "prompt 2"], "completions": ["completion 1", "completion 2"]}
{"session_id": 1, "prompts": ["prompt 3", "prompt 4"], "completions": ["completion 3", "completion 4"]}
...
```
Please refer to [this](../dataset_generator/README.md) to create synthetic prompts or convert existing datasets to one of these formats before generating workloads.

The workload generator will produce a workload file that looks like the following. Each logical timestamp is associated with a list of prompts that need to be dispatched at the same time.

```json
{
    "timestamp": 19, 
    "requests": 
    [
        {
            "prompt": "I need to understand data science...", 
            "prompt_length": 101, 
            "output_length": null,
            "session_id": 0
        },
        {
            "prompt": "...",
            "prompt_length": "...", 
            "output_length": "...",
            "session_id": "..."
        }
    ]
}
```

And it will also generate figures to illustrate this workload.

![workload-plot](workload-plot-example.png)

## Generate workload file

The workload generator currently supports the following workload types: static workload that supports static workload (QPS, input/output lengths), synthetic dynamic workload, Grafana exported statistics, and actual LLM serving trace (Azure LLM trace). The output workload will be stored as a `workload.jsonl` under the output directory specified by `--output-dir`. Refer to the previous step to generate a `$PROMPT_FILE`.

> **Note** All generator invocations should be done under the benchmark home (i.e., `/aibrix/benchmarks/`)

### Generate a session-aware Agent workload

Agent workloads contain related model calls, parallel tool calls, retries,
waits, and join points. The Agent generator emits model calls in the existing
`requests` field and structural nodes in an additional `events` field. Existing
benchmark clients therefore remain compatible and ignore the structural events.

Session, task, node, and state identifiers are deterministic SHA-256-derived
aliases. The generated trace contains no production prompt or tool content.

```shell
python -m generator.workload_generator.workload_generator \
    --trace-type agent \
    --agent-config generator/workload_generator/config/examples/agent-session-config.json \
    --tokenizer "Qwen/Qwen2.5-Coder-7B-Instruct" \
    --output-dir output/agent \
    --output-format jsonl
```

The configuration controls the number and arrival rate of sessions, turns per
session, parallel tool fan-out, tool/model latency, retry probability, context
growth, and random seed:

```json
{
  "num_sessions": 10,
  "session_arrival_rate_rps": 0.5,
  "turns_per_session": [2, 5],
  "parallel_tools": [1, 4],
  "tool_latency_ms": [100, 1500],
  "model_latency_ms": [100, 400],
  "think_time_ms": [250, 3000],
  "retry_probability": 0.1,
  "max_tool_retries": 1,
  "initial_prompt_tokens": 512,
  "context_growth_tokens": 256,
  "tool_result_tokens": 128,
  "output_tokens": 128,
  "seed": 17
}
```

Each timestamp retains the normal replay surface and may also contain graph
events:

```json
{
  "schema_version": "aibrix.agent-session.v1",
  "timestamp": 350,
  "requests": [],
  "events": [
    {
      "session_id": "session_...",
      "task_id": "task_...",
      "node_id": "node_...",
      "parent_ids": ["node_..."],
      "node_type": "tool",
      "duration_ms": 245,
      "status": "succeeded"
    }
  ]
}
```

### Generate a workload file based with constant target QPS (synthetic patterns)

```shell
export TARGET_QPS=1
export PROMPT_FILE="output/dataset/synthetic_shared.jsonl"

python -m generator.workload_generator.workload_generator \
    --prompt-file $PROMPT_FILE \
    --interval-ms 1000 \
    --duration-ms 300000 \
    --target-qps $TARGET_QPS \
    --trace-type constant \
    --tokenizer "Qwen/Qwen2.5-Coder-7B-Instruct" \
    --output-dir "output" \
    --output-format jsonl 
```

### Generate a workload file based on workload patterns (synthetic patterns)

You can generate a workload file based on synthetic traffic (QPS), input lengths (prompt lengths), and output lengths (completion lengths) patterns. Currently, we support 4 patterns (`'quick_rising'`, `'slow_rising'`, `'slight_fluctuation'`, `'severe_fluctuation'`), described [here](distribution.py).

```shell
python -m generator.workload_generator.workload_generator \
    --prompt-file $PROMPT_FILE \
    --interval-ms 1000 \
    --duration-ms 300000 \
    --trace-type synthetic \
    --traffic-pattern "slight_fluctuation" \
    --prompt-len-pattern "slight_fluctuation" \
    --completion-len-pattern "slight_fluctuation" \
    --tokenizer "Qwen/Qwen2.5-Coder-7B-Instruct" \
    --output-dir "./output" --output-format jsonl 
```

Alternatively, you could specify fluctuation patterns in a .json file and pass it to the generator like the following. Example configuration files are under the `config` directory.

```shell
export TRAFFIC_PATTERN_FILE="generator/workload_generator/config/examples/traffic-config.json"
export PROMPT_LEN_FILE="generator/workload_generator/config/examples/prompt-len-config.json"
export COMPLETION_LEN_FILE="generator/workload_generator/config/examples/completion-len-config.json"
python -m generator.workload_generator.workload_generator \
    --prompt-file $PROMPT_FILE \
    --interval-ms 1000 \
    --duration-ms 1400000 \
    --trace-type synthetic \
    --traffic-pattern-config $TRAFFIC_PATTERN_FILE \
    --prompt-len-pattern-config $PROMPT_LEN_FILE \
    --completion-len-pattern-config $COMPLETION_LEN_FILE \
    --tokenizer "Qwen/Qwen2.5-Coder-7B-Instruct" \
    --output-dir "./output" \
    --output-format jsonl 
```

Here `--interval-ms` specifies the granularity of concurrently dispatched requests (in milliseconds). `--duration-ms` specifies the total length of the trace in milliseconds.

The file will be stored under the `output` folder based on the name of different patterns. And the plot illustrating the workload pattern will be under the `plot` directory.

### Generate a workload file based on Grafana exported .csv statistics files

```shell
export TRAFFIC_FILE=${PATH_TO_TRAFFIC_FILE}
export PROMPT_LEN_FILE=${PATH_TO_PROMPT_LEN_FILE}
export COMPLETION_LEN_FILE=${PATH_TO_COMPLETION_LEN_FILE}

python -m generator.workload_generator.workload_generator \
    --prompt-file $PROMPT_FILE \
    --interval-ms 1000 \
    --duration-ms 1800000 \
    --trace-type stat \
    --traffic-file "$TRAFFIC_FILE" \
    --prompt-len-file "$PROMPT_LEN_FILE" \
    --completion-len-file "$COMPLETION_LEN_FILE"  \
    --tokenizer "Qwen/Qwen2.5-Coder-7B-Instruct" \
    --output-dir "./output" \
    --output-format jsonl \
    --qps-scale 1.0 \
    --output-scale 1.0 \
    --input-scale 1.0 \
    --stat-trace-type "maas" 
```

The scaling factor here (e.g., `qps-scale`) scales down the rate from the original trace to the desired rate, i.e., if the peak rate in the original file is 80 and the desired peak rate is 8, the scale is set to 10.0.

#### `maas` trace type 
- With `maas` trace type, the generator assumes the `$TRAFFIC_FILE` to be in the following format:
```
"Time","Total","Success","4xx Error"
2024-10-1 00:00:00,100,99,1
```

- `"$PROMPT_LEN_FILE"` to be in the following format:
```
"Time","P50","P70","P90","P99"
```

- `"$COMPLETION_LEN_FILE"` to be in the following format:
```
"Time","P50","P70","P95","P99"
```

#### `cloudide` trace type 
- With `cloudide` trace type, the generator assumes the `$TRAFFIC_FILE` to be in the following format -- the `"Rate"` column could have arbitrary names:
```
"Time","Rate"
```

- `"$PROMPT_LEN_FILE"` to be in the following format:
```
"Time","recv_bytes","sent_bytes"
```

- `"$COMPLETION_LEN_FILE"` to be in the following format:
```
"Time","recv_bytes","sent_bytes"
```

#### Indicate the length of prompt/completion
In this case, you can also indicate the request's prompt length using the `--prompt-len-file` config, or the output length using the `--completion-len-file`.
Based on these parameters, the generator will select the proper length in the prompt_file to simulate the length of the real flow's load.

The format of the file should follow the table header format and have the **exact same row length** as the traffic file:
```
P50,P70,P99
2000,4000,10000
...
2000,4000,10000(same row size with traffic file)
```

And the plot illustrating the workload pattern will be under the `plot` directory.

### Generate a workload file based on Azure LLM Trace

To produce a workload based on [Azure LLM Trace](https://github.com/Azure/AzurePublicDataset/tree/master/data), use the following commands:

```bash
wget https://raw.githubusercontent.com/Azure/AzurePublicDataset/refs/heads/master/data/AzureLLMInferenceTrace_conv.csv -O /tmp/AzureLLMInferenceTrace_conv.csv

export AZURE_TRACE_NAME=/tmp/AzureLLMInferenceTrace_conv.csv
python -m generator.workload_generator.workload_generator \
    --traffic-file $AZURE_TRACE_NAME \
    --prompt-file $PROMPT_FILE \
    --interval-ms 1000 \
    --duration-ms 600000 \
    --trace-type azure \
    --group-interval-seconds 1 \
    --tokenizer "Qwen/Qwen2.5-Coder-7B-Instruct" \
    --output-dir "output"
```

Note that the trace file contains both input and output lengths. Therefore, the dataset in `$SHAREGPT_FILE_PATH` needs to be tokenized to be able to sample based on their input/output token lengths. Therefore, it is required to specify a tokenizer to generate based on this trace. Use `--group-interval-seconds` to specify the grouping interval from the original trace. The file will be stored under the `output` folder and the plot illustrating the workload pattern will be under the `plot` directory.

### Generate a workload file based on Mooncake Trace

```bash
wget https://raw.githubusercontent.com/kvcache-ai/Mooncake/refs/heads/main/FAST25-release/traces/conversation_trace.jsonl -O /tmp/Mooncake_trace.jsonl
export MOONCAKE_TRACE_NAME=/tmp/Mooncake_trace.jsonl
python -m generator.workload_generator.workload_generator \
    --traffic-file $MOONCAKE_TRACE_NAME \
    --duration-ms 600000 \
    --trace-type mooncake \
    --tokenizer "Qwen/Qwen2.5-Coder-7B-Instruct" \
    --output-dir "output"
```

Use [client](../../client/README.md) to test the generated trace locally. 



## Fit a traffic pattern to a real trace

The synthetic patterns above are chosen by hand, so the burstiness of a synthetic workload is an assumption. `trace_profiler` measures it instead: point it at a real trace and it reports the arrival shape and emits the `--traffic-pattern-config` that fits it.

```shell
python -m generator.workload_generator.trace_profiler $TRACE_FILE --hours 24 --emit traffic-config.json
```

For repeated bursts, the profiler adds the median burst duration and the median gap between bursts. It writes the result as `period_len_ms` with a minimum of 1,000 ms. A 30-second burst followed by a 30-second gap gives a period of 60,000 ms.

Then feed the emitted file back in:

```shell
python -m generator.workload_generator.workload_generator \
    --prompt-file $PROMPT_FILE \
    --interval-ms 1000 \
    --duration-ms 300000 \
    --trace-type synthetic \
    --traffic-pattern-config traffic-config.json \
    --tokenizer "Qwen/Qwen2.5-Coder-7B-Instruct" \
    --output-dir "./output" --output-format jsonl
```

Trace layouts are detected from the header, so Azure LLM/LMM (`TIMESTAMP,ContextTokens,GeneratedTokens`), BurstGPT (`Timestamp,Request tokens,Response tokens`), Mooncake jsonl (`timestamp,input_length,output_length`) and this generator's own jsonl output all work. Reading streams and stops at `--hours`, so one day of a multi-GB trace costs one day of parsing; pass `--hours 0` for the whole file.

### What it reports

Besides the measured rates and length mix, it names the arrival shape — `flat`, `diurnal`, `micro_bursty`, `bursty`, `spiky`, `plateau`, `onoff`, or `too_few_bursts` — and explains the consequence. Three of the measurements are worth knowing about:

- **The bin width adapts.** A trace averaging 0.04 req/s puts about one arrival in a 30 s bin, so every bin is noise and burst detection returns one "burst" per active bin; a trace averaging 29 req/s puts 900 in the same bin and smooths real bursts away. `--bin` is a lower bound, widened until a typical bin holds enough arrivals.
- **Burstiness is measured conditional on the local rate.** The CV of raw inter-arrival times over a varying trace mixes a slow stretch with a fast one and reads above 1 even when every stretch is Poisson. Putting that number into `noise` would count the same variance twice, once as noise and again as the pattern.
- **A window is not the trace.** When the read stops at `--hours`, the profile says so. The first day of a two-month trace can have a different shape from the rest of it.

### When the synthetic model cannot reproduce the trace

`--trace-type synthetic` generates `rate(t) = A·sin(ωt) + B + N(0, σ²)` (see [distribution.py](distribution.py)). Staying non-negative requires `A ≤ B`, which bounds the peak at twice the mean, and a sine is above its own mean half the time. A trace whose peak is 10× its mean, or which is idle 80% of the time, is not a sine at any `(A, B, period)`.

The profiler checks both properties against the trace and prints the mismatch. It still writes a fitted config, but the fit is smoother than the trace — which is the optimistic direction for whatever is being benchmarked, so the mismatch is worth reading. For example, BurstGPT over its full extent is above its own mean 20% of the time and goes fully idle; a fitted sine reproduces neither.

## Utility for workload manipulation
### Concatenate workload files
```bash
python utility.py --mode concat --input-files ${WORKLOAD1_FILE} ${WORKLOAD2_FILE}  --output-file concat.jsonl
```

### Merge workload files
```bash
python utility.py --mode merge --input-files ${WORKLOAD1_FILE} ${WORKLOAD2_FILE}  --output-file merge.jsonl
```
