# LSP-assisted speculative decoding for Go

Can a language server propose cheaper draft tokens than n-gram lookup or a neural drafter? This repository measures that question for single-sequence Go generation on a pruned llama.cpp tree. gopls supplies text. llama.cpp tokenizes it, verifies it with the target model, and samples every output token as usual.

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
| `common/lsp-index.h` | Index format, trigger parsing, candidate ranking |
| `common/speculative.cpp` | LSP drafter, async path, local index path, fallback |
| `common/arg.cpp`, `common/common.h` | Options and configuration |
| `examples/speculative-simple/` | Single-sequence verification and tracing driver |
| `examples/lsp-draft/` | gopls sidecar, index producer, benchmark scripts, Go prefixes |
| `tests/test-lsp-index.cpp` | Index and trigger behavior test |
| `report/` | Typst report, PDF, per-trial JSON |

## Build

Requirements: CMake, a C++17 compiler, Go 1.22+ and `gopls` for the sidecar. On macOS the Metal backend is enabled by default.

```sh
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release \
    -DLLAMA_BUILD_EXAMPLES=ON -DLLAMA_BUILD_TESTS=ON -DLLAMA_BUILD_SERVER=OFF
cmake --build build --target llama-speculative-simple test-lsp-index -j
ctest --test-dir build -R test-lsp-index --output-on-failure

(cd examples/lsp-draft && go build -o ../../build/bin/lsp-draft .)
```

Model weights are not included. Set `MODEL` to an Inkling 2 Mini GGUF and, if available, `DSPARK` to the matching drafter head.

## Run

Build an index from the prompt. The index producer never reads generated output.

```sh
build/bin/lsp-draft -index \
    -root examples/lsp-draft/workload -file generation.go \
    < examples/lsp-draft/workload/repeated.prefix > build/index.json
```

Generate with the indexed drafter and DSpark fallback:

```sh
build/bin/llama-speculative-simple \
    -m "$MODEL" -md "$DSPARK" \
    -bf examples/lsp-draft/workload/repeated.prefix --no-escape \
    --spec-type lsp,draft-dspark \
    --spec-lsp-index build/index.json --spec-lsp-index-copy \
    --spec-lsp-trust-match 4 --spec-lsp-index-min 0 \
    --spec-draft-n-max 2 --spec-rollback-slots 8 \
    --temp 0 --seed 42 -c 1024 -b 1024 -ub 1024 -n 192
```

`--spec-lsp-index-min 0` enables acceptance-adaptive routing between local drafts and DSpark. Use `--spec-lsp-port 8765` and a running `lsp-draft` sidecar to test per-round HTTP completion instead.

Benchmark the matched matrix:

```sh
python3 examples/lsp-draft/bench.py \
    --binary build/bin/llama-speculative-simple --model "$MODEL" --dspark "$DSPARK" \
    --sidecar build/bin/lsp-draft --ctx 1024 --cap 2 --tokens 192 --repeat 3 \
    --rollback-slots 8 --index-min 0 \
    --modes none dspark index-trust+dspark --out experiment-results
python3 examples/lsp-draft/collect.py experiment-results > report/index-cap2-routing.json
```

Compile the report:

```sh
typst compile report/report.typ report/report.pdf
```

## Tests

```sh
ctest --test-dir build -R test-lsp-index --output-on-failure
(cd examples/lsp-draft && LSP_DRAFT_LIVE=1 go test -count=1 -race ./...)
python3 -m unittest examples/lsp-draft/test_replay.py
python3 examples/lsp-draft/check_verifier.py \
    --binary build/bin/llama-speculative-simple --model "$MODEL" --index --temp 0
```

The verifier test forces full rejection, partial acceptance and full acceptance through bounded rollback at temperatures 0 and 0.8.

## Scope and limitations

- Go source, single sequence, append-only continuation. No edits, imports, snippets or agent integration.
- Main speed result is greedy on one host and one model. Sampled exactness was not preserved in every run.
- The index is static for a generation. Newly declared variables and shadowed bindings are not resolved.
- A two-token cap is an empirical speed/parity tradeoff. Larger caps produce more throughput but are more likely to change output.
- No model architecture or inference kernel changes. The target verifier and sampler remain authoritative.

## License and provenance

This is a modified, pruned distribution of [llama.cpp](https://github.com/ggml-org/llama.cpp) at `a105b192467c08611c1a00aec4f322bb947275ee`, under the MIT license. See [LICENSE](LICENSE) and [NOTICE](NOTICE). The research additions are released under the same terms. This repository is not affiliated with or endorsed by the llama.cpp project.
