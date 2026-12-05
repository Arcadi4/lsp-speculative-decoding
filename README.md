# LSP-assisted speculative decoding for Go

Can a language server propose cheaper draft tokens than n-gram lookup or a neural drafter? This experiment compares them on single-sequence Go generation. gopls supplies text. llama.cpp tokenizes it, verifies it with the target model, and samples every output token as usual.

## Result

Six Go source prefixes, 192-token greedy continuations, one Apple M4 Max:

| Configuration | Decode tokens/s | Output matches ordinary |
|---|---:|---:|
| Ordinary decoding | 28.59 | reference |
| DSpark, 2-token drafts | 36.68 | 10 / 12 |
| Prebuilt gopls index + DSpark, 2-token drafts | **39.78** | **12 / 12** |

The optimized hybrid was **1.42x** ordinary decoding in median paired runs and **1.07x** DSpark on the pairs where both matched the reference. Building the index while the model loaded gave **1.23x** ordinary and **1.03x** DSpark in start-to-exit throughput on the repeated-field prompt.

The gain came from moving gopls work out of the decode loop. A blocking gopls request per round reached 15.86 tokens/s against 17.92 for ordinary decoding. Overlapping requests with decoding removed most of the wait, but only 20 of 204 replies still contained a suffix worth verifying, so throughput stayed at 0.99x ordinary.

Draft width mattered more than expected. Longer drafts saved target batches but changed the output on some prompts, because batched inference changes target logits. A two-token cap kept all 12 greedy continuations token-identical. At temperature 0.8, 3 of 6 hybrid continuations still diverged. The target sampler is unchanged; exact seeded output is not guaranteed for every batch shape.

Full method, ablations and caveats are in [report/report.pdf](report/report.pdf).

## How it works

1. Before generation, `lsp-draft -index` reads the exact prompt plus sibling Go files. gopls resolves visible receivers and members. The result is a small JSON index.
2. During decoding, the C++ adapter finds a bare partial (`Acc`) or selector (`entry.Acc`) in committed text. It ranks indexed candidates by prior use and tokenizes only the bytes it would append.
3. The proposal goes through the existing llama.cpp verifier. The target samples each token. Agreement commits the draft; disagreement commits the target token and rolls back with bounded recurrent slots.
4. If no local proposal is useful, DSpark or n-gram runs. The engine never trusts a proposal as output.

```mermaid
flowchart LR
    P[Prompt + Go package] --> I[gopls index]
    C[Committed source] --> T{Cursor eligible?}
    I --> T
    T -- no --> D[DSpark / n-gram / target]
    T -- yes --> L[Local suffix]
    L --> V[Target verifier]
    V -- accept --> H[Commit draft + target token]
    V -- reject --> R[Commit target token + rollback]
    D --> H
    R --> C
    H --> C
```

The repository also contains the earlier HTTP sidecar path (`POST /draft`), the asynchronous request scheduler and the replay tooling used to compare policies. Those are kept as experiment code, not as the recommended path.

## Repository layout

| Path | Contents |
|---|---|
| [decoder/](decoder/) | C++ index, HTTP and indexed drafters, verification driver and tracing |
| [lsp-draft/](lsp-draft/) | Go sidecar, index producer, workloads, benchmarks and replay |
| [scripts/](scripts/) | Model downloads and reproduction of the six-prompt routing study |
| [tests/](tests/) | C++ index and trigger tests |
| [report/](report/) | Typst source, PDF and per-trial JSON |
| `llama.cpp/` | Pinned, unmodified upstream submodule |

## Build and download weights

Use macOS or Linux with Git, CMake 3.19+, `patch`, a C++17 compiler, Go 1.22+, `gopls`, Python 3.10+ and `curl`. The Python scripts use only the standard library. Metal is enabled by default on macOS. The measurements used Go 1.27.4 and gopls 0.24.0.

From the repository root:

```sh
git submodule update --init llama.cpp
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release
cmake --build build -j
scripts/download-models.sh
```

CMake builds the driver, Go sidecar and index test. It applies [the integration patch](decoder/llama-common.patch) to build-local copies of llama.cpp's common sources. The submodule stays unchanged. Use a fresh build directory when switching from the old vendored tree.

The download needs about 18.1 GB of disk space. It fetches [Inkling 2 Mini IQ4_NL](https://huggingface.co/ggml-org/Inkling-2-Mini-GGUF/tree/0bdc580634ceac4c4d921f452777bf44228de9af) and the [DSpark Q8_0 head](https://huggingface.co/unsloth/Inkling-2-Mini-GGUF/tree/8078d149286eec7193795413b9e0643da6d11fa1) into `models/`. Rerun the script to resume interrupted transfers. It checks both SHA-256 hashes against the report and reuses matching files. You can build and run the model-free tests without downloading either file.

## Run

Build an index from the prompt. The index producer never reads generated output.

```sh
MODEL=models/Inkling-2-Mini-IQ4_NL.gguf
DSPARK=models/dspark-Inkling-2-Mini-Q8_0.gguf
build/bin/lsp-draft -index \
    -root lsp-draft/workload -file generation.go \
    < lsp-draft/workload/repeated.prefix > build/index.json
```

Generate with the indexed drafter and DSpark fallback:

```sh
build/bin/llama-speculative-simple \
    -m "$MODEL" -md "$DSPARK" \
    -bf lsp-draft/workload/repeated.prefix --no-escape \
    --spec-type lsp,draft-dspark \
    --spec-lsp-index build/index.json --spec-lsp-index-copy \
    --spec-lsp-trust-match 4 --spec-lsp-index-min 0 \
    --spec-draft-n-max 2 --spec-rollback-slots 8 \
    --temp 0 --seed 42 -c 1024 -b 1024 -ub 1024 -n 192
```

`--spec-lsp-index-min 0` enables acceptance-adaptive routing between local drafts and DSpark. Use `--spec-lsp-port 8765` and a running `lsp-draft` sidecar to test per-round HTTP completion instead.

## Reproduce the routing experiment

Run ordinary decoding, DSpark and three indexed routing thresholds on six prompts, twice each. The script extracts the CSV, color and token prefixes from the installed Go distribution. Use the reported Go version for matching source text.

```sh
scripts/reproduce.sh
```

The script writes traces and `index-cap2-routing.json` under a new `experiment-results/` directory, separate from the [published measurements](report/index-cap2-routing.json). For a shorter check, run `TOKENS=8 REPEAT=1 scripts/reproduce.sh build/smoke`. Set `MODEL`, `DSPARK` or `BUILD_DIR` in the environment to use other paths.

Compile the report:

```sh
typst compile report/report.typ report/report.pdf
```

## Tests

```sh
ctest --test-dir build -R test-lsp-index --output-on-failure
(cd lsp-draft && LSP_DRAFT_LIVE=1 go test -count=1 -race ./...)
python3 -m unittest discover -s lsp-draft
```

With the target weights:

```sh
for temp in 0 0.8; do
    python3 lsp-draft/check_verifier.py --binary build/bin/llama-speculative-simple \
        --model models/Inkling-2-Mini-IQ4_NL.gguf --index --temp "$temp"
done
```

The verifier test forces full rejection, partial acceptance and full acceptance through bounded rollback at temperatures 0 and 0.8.

## Scope and limitations

- Go source, single sequence, append-only continuation. No edits, imports, snippets or agent integration.
- Main speed result is greedy on one host and one model. Sampled exactness was not preserved in every run.
- The index is static for a generation. Newly declared variables and shadowed bindings are not resolved.
- A two-token cap is an empirical speed/parity tradeoff. Larger caps produce more throughput but are more likely to change output.
- No model architecture or inference kernel changes. The target verifier and sampler remain authoritative.

## License and provenance

The research code and adapted verification driver use the MIT license. [llama.cpp](https://github.com/ggml-org/llama.cpp) is pinned to the published tree's upstream revision `a105b192467c08611c1a00aec4f322bb947275ee`. See [LICENSE](LICENSE) and [NOTICE](NOTICE). This repository is not affiliated with or endorsed by the llama.cpp project.
