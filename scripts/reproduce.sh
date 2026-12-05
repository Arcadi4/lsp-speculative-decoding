#!/bin/sh
# Reproduce the two-token routing study without overwriting the published trials.
set -eu
cd "$(dirname "$0")/.."

bin=${BUILD_DIR:-build}/bin
out=${1:-experiment-results}
model=${MODEL:-models/Inkling-2-Mini-IQ4_NL.gguf}
draft=${DSPARK:-models/dspark-Inkling-2-Mini-Q8_0.gguf}
if [ ! -f "$model" ] || [ ! -f "$draft" ]; then
    echo 'Missing model weights. Run scripts/download-models.sh first.' >&2
    exit 1
fi
mkdir "$out"
python3 lsp-draft/holdout.py "$out/holdout"

run() {
    python3 lsp-draft/bench.py --binary "$bin/llama-speculative-simple" --sidecar "$bin/lsp-draft" \
        --model "$model" --dspark "$draft" --ctx 1024 --cap 2 --rollback-slots 8 --ngram-key 4 \
        --tokens "${TOKENS:-192}" --shuffle-seed 219 --repeat "${REPEAT:-2}" \
        --modes none dspark index-trust+dspark --index-grid 0 1 2 \
        --out "$out/$1" --root "$2" --file "$3"
}
run ledger lsp-draft/workload generation.go
run csv "$out/holdout/csv" writer.go
run color "$out/holdout/color" color.go
run token "$out/holdout/token" position.go
python3 lsp-draft/collect.py "$out/color" "$out/csv" "$out/ledger" "$out/token" > "$out/index-cap2-routing.json"
