# lsp-draft

Go sidecar and evaluation tools for the LSP drafting experiment.

## Sidecar

The service keeps the committed Go source in a gopls overlay. It never writes to the repository.

```sh
(cd examples/lsp-draft && go build -o ../../build/bin/lsp-draft .)
build/bin/lsp-draft -root examples/lsp-draft/workload -file generation.go -port 8765
```

`POST /draft` with the committed UTF-8 source as `text/plain`. The response is either a plain-text suffix to append, or `204` when there is no safe append-only completion. `GET /stats` returns request and latency counters. Completions that would replace existing text, add imports, execute a command or expand a snippet are discarded.

## Index mode

`-index` reads the exact prompt on stdin and writes one JSON object to stdout:

```sh
build/bin/lsp-draft -index -root examples/lsp-draft/workload -file generation.go \
    < examples/lsp-draft/workload/repeated.prefix > index.json
```

The output lists receiver-to-member candidates and package-scope names resolved by gopls. It does not read generated text and does not need model weights.

## Scripts

| Script | Purpose |
|---|---|
| `bench.py` | Matched decoding matrix with optional cold index build |
| `collect.py` | Per-trial summary from a benchmark output directory |
| `check_verifier.py` | Forced rejection, partial and full acceptance checks |
| `replay.py` | Offline token-level replay using the pinned target vocabulary |
| `sweep.py` | Replay policy comparison against a live sidecar |
| `holdout.py` | Isolated `image/color` and `go/token` prefixes |
| `route_oracle.py` | Retrospective batch-count ceiling over observed traces |

Workload prefixes live in `workload/`. The target file stays off disk; gopls sees it only through the overlay.

## Tests

```sh
LSP_DRAFT_LIVE=1 go test -count=1 -race ./...
python3 -m unittest test_replay.py
```
