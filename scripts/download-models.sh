#!/bin/sh
# Fetch the exact target and DSpark head used in report/report.typ.
set -eu
cd "$(dirname "$0")/.."
mkdir -p models
cd models

verify() {
    if command -v sha256sum >/dev/null; then
        printf '%s  %s\n' "$1" "$2" | sha256sum -c -
    else
        printf '%s  %s\n' "$1" "$2" | shasum -a 256 -c -
    fi
}

fetch() {
    repo=$1 revision=$2 file=$3 digest=$4
    if [ -f "$file" ]; then
        verify "$digest" "$file" || {
            echo "Wrong checksum. Move models/$file aside before retrying." >&2
            exit 1
        }
        return
    fi
    echo "Downloading $file from $repo"
    curl --fail --location --retry 3 --continue-at - --output "$file.part" \
        "https://huggingface.co/$repo/resolve/$revision/$file"
    verify "$digest" "$file.part" || {
        echo "Wrong checksum. Remove models/$file.part before retrying." >&2
        exit 1
    }
    mv "$file.part" "$file"
}

fetch ggml-org/Inkling-2-Mini-GGUF 0bdc580634ceac4c4d921f452777bf44228de9af \
    Inkling-2-Mini-IQ4_NL.gguf cbdf3fa9dc50a4124977980f37da4f1fa764b0cfe800d275cd43d26ce2a81af4
fetch unsloth/Inkling-2-Mini-GGUF 8078d149286eec7193795413b9e0643da6d11fa1 \
    dspark-Inkling-2-Mini-Q8_0.gguf 3da00cf7c31bbe5662b3c0d373ecf782d74d32ef43990acc158ce60c2add72e0
