# speculative-simple

Single-sequence driver used to test speculative drafting and verification. This fork adds LSP draft sources and tracing on top of the upstream example.

## Flags

| Flag | Effect |
|---|---|
| `--spec-type` | Ordered drafter list, for example `lsp,draft-dspark` or `lsp,ngram-simple` |
| `--spec-draft-n-max` | Maximum proposed tokens per round |
| `--spec-lsp-port` | Loopback port for the HTTP sidecar |
| `--spec-lsp-async` | Keep one HTTP request in flight while decoding continues |
| `--spec-lsp-wait-ms` | Wait at most N ms for a newly launched request |
| `--spec-lsp-index` | Load a prebuilt gopls index; no HTTP during decoding |
| `--spec-lsp-index-copy` | Reuse the committed continuation after an indexed name |
| `--spec-lsp-index-span` | Search prior committed tokens for an anchored continuation |
| `--spec-lsp-index-chunk` | Verify at most N index tokens per batch and retain the tail |
| `--spec-lsp-trust-match` | Allow a copied span without a symbol anchor after N matching tokens |
| `--spec-lsp-index-min` | Minimum draft length; `0` selects by observed acceptance |
| `--spec-rollback-slots` | Fix the target recurrent-state layout across compared runs |

## Tracing

Set `LLAMA_SPEC_TRACE=path.jsonl` to write token IDs, hex token pieces, the prompt, round timings and rollback-slot counts. Set `LLAMA_SPEC_LOGIT_POS=N` to log the top two target logits at zero-based output position `N`.

Traces contain the complete generated document. Treat them as source.

Build and test commands are in the repository root [README](../../README.md). Measurements are in [report/report.pdf](../../report/report.pdf).
