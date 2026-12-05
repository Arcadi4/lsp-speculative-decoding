#!/usr/bin/env python3
"""Replay ordinary decoding traces against the LSP draft sidecar.

JSONL input, one run per line: ``{"prompt": str, "tokens": [int], "pieces": [hex bytes]}``.
Reference tokens are never retokenized; the returned text suffix is tokenized
with the pinned target GGUF via libllama (vocab_only, add_special=false,
parse_special=false), as the C++ LSP path does. A round accepts a matching draft
prefix (at most --cap), commits it plus the target bonus token, and stops at the
trace budget; invalid UTF-8 boundaries and non-trigger positions are skipped.
Request positions mirror the C++ identifier-like byte gate plus the sidecar's
selector/identifier trigger.

The last trace token is always reserved for the target bonus, so it is never
drafted. Rounds count every target verification step, including trigger/UTF-8
skips and abstained or failed requests; rounds + accepted tokens == trace tokens.

The JSON report separates draft coverage (nonempty draft rounds / rounds),
accepted token share (accepted / trace tokens), matched per round, matched per
request, offered-denominator per-position acceptance, latency, and a whole-trace
zero-wait bound plus sync throughput estimate. Supply ordinary per-token
latency with --target-ms-per-token.
"""

from __future__ import annotations

import argparse
import codecs
import ctypes
import ctypes.util
import dataclasses
import http.client
import json
import math
import os
import sys
import time
import unicodedata
from pathlib import Path
from typing import Any
from urllib.parse import urlparse

ENDPOINT = "http://127.0.0.1:8765/draft"
MAX_REQUEST_BYTES = 4 * 1024 * 1024
MAX_RESPONSE_BYTES = 1024 * 1024
MAX_ADAPTIVE_CAP = 16


class _ModelParams(ctypes.Structure):
    # include/llama.h::llama_model_params; default values are checked below.
    _fields_ = [
        ("devices", ctypes.c_void_p), ("tensor_buft_overrides", ctypes.c_void_p),
        ("n_gpu_layers", ctypes.c_int32), ("split_mode", ctypes.c_int32),
        ("load_mode", ctypes.c_int32), ("lazy_mode", ctypes.c_int32),
        ("main_gpu", ctypes.c_int32), ("tensor_split", ctypes.POINTER(ctypes.c_float)),
        ("progress_callback", ctypes.c_void_p), ("progress_callback_user_data", ctypes.c_void_p),
        ("kv_overrides", ctypes.c_void_p), ("vocab_only", ctypes.c_bool),
        ("check_tensors", ctypes.c_bool), ("use_extra_bufts", ctypes.c_bool),
        ("no_host", ctypes.c_bool), ("no_alloc", ctypes.c_bool), ("load_mtp", ctypes.c_bool),
    ]


def _sig(lib: ctypes.CDLL, name: str, args: list[Any], result: Any) -> Any:
    fn = getattr(lib, name)
    fn.argtypes, fn.restype = args, result
    return fn


def _load_library(explicit: str | None) -> ctypes.CDLL:
    names = ("libllama.dylib", "libllama.so", "llama.dll")
    base = Path(explicit or os.environ.get("LLAMA_LIB", ""))
    if base.name:
        candidates = [str(base / name) for name in names] if base.is_dir() else [str(base)]
    else:
        root = Path(__file__).resolve().parents[2]
        candidates = [str(root / d / n) for d in ("build/bin", "build-lsp/bin") for n in names]
        candidates += [ctypes.util.find_library("llama") or "", *names]
    for candidate in filter(None, candidates):
        try:
            return ctypes.CDLL(candidate)
        except OSError:
            pass
    raise RuntimeError("cannot load libllama; pass --llama-lib")


def load_vocab(gguf: str, lib_path: str | None = None) -> tuple[Any, str]:
    """Load only the pinned GGUF vocabulary and return (encode, library path)."""
    if not os.path.isfile(gguf):
        raise RuntimeError(f"target GGUF not found: {gguf}")
    lib = _load_library(lib_path)
    defaults = _sig(lib, "llama_model_default_params", [], _ModelParams)
    load = _sig(lib, "llama_model_load_from_file", [ctypes.c_char_p, _ModelParams], ctypes.c_void_p)
    get_vocab = _sig(lib, "llama_model_get_vocab", [ctypes.c_void_p], ctypes.c_void_p)
    tokenize = _sig(lib, "llama_tokenize", [
        ctypes.c_void_p, ctypes.c_char_p, ctypes.c_int32,
        ctypes.POINTER(ctypes.c_int32), ctypes.c_int32, ctypes.c_bool, ctypes.c_bool,
    ], ctypes.c_int32)
    params = defaults()
    if (params.n_gpu_layers, params.split_mode, params.load_mode, params.lazy_mode) != (-1, 1, -1, 1):
        raise RuntimeError("libllama model-params layout mismatch; update _ModelParams")
    params.vocab_only = True
    model = load(os.fsencode(gguf), params)
    vocab = get_vocab(model) if model else None
    if not model or not vocab:
        raise RuntimeError(f"cannot load vocabulary from {gguf}")

    def encode(text: str) -> list[int]:
        data = text.encode("utf-8")
        needed = tokenize(vocab, data, len(data), None, 0, False, False)
        if needed < 0:
            needed = -needed
        if not needed:
            return []
        buffer = (ctypes.c_int32 * needed)()
        written = tokenize(vocab, data, len(data), buffer, needed, False, False)
        if written < 0:
            raise RuntimeError("tokenization failed")
        return list(buffer[:written])

    return encode, lib_path or os.environ.get("LLAMA_LIB") or "auto"


@dataclasses.dataclass(frozen=True)
class Trace:
    name: str
    prompt: str
    tokens: tuple[int, ...]
    pieces: tuple[bytes, ...]


def load_traces(path: str) -> list[Trace]:
    traces = []
    with open(path, encoding="utf-8") as handle:
        for number, line in enumerate(handle, 1):
            if not line.strip():
                continue
            where = f"{path}:{number}"
            try:
                obj = json.loads(line)
                prompt, tokens, pieces = obj["prompt"], obj["tokens"], obj["pieces"]
                if not isinstance(prompt, str) or not all(isinstance(t, int) and not isinstance(t, bool) for t in tokens):
                    raise TypeError("prompt must be text and tokens must be integers")
                if len(tokens) != len(pieces):
                    raise ValueError("pieces must match tokens")
                trace = Trace(str(obj.get("name") or where), prompt,
                              tuple(tokens), tuple(bytes.fromhex(piece) for piece in pieces))
            except (KeyError, TypeError, ValueError) as exc:
                raise ValueError(f"{where}: invalid trace ({exc})") from exc
            traces.append(trace)
    return traces


def layout(prompt: str, pieces: tuple[bytes, ...]) -> tuple[list[str], list[bool]]:
    decoder = codecs.getincrementaldecoder("utf-8")("strict")
    chunks: list[str] = []
    valid, malformed = [True], False
    for piece in pieces:
        if malformed:
            chunk = ""
        else:
            try:
                chunk = decoder.decode(piece)
            except UnicodeDecodeError:
                malformed = chunk = ""
        chunks.append(chunk)
        valid.append(not malformed and not decoder.getstate()[0])
    return chunks, valid


def detect_trigger(doc: str) -> str | None:
    if not doc:
        return None
    index, has_letter = len(doc), False
    while index > 0:
        char, cat = doc[index - 1], unicodedata.category(doc[index - 1])
        if not (char == "_" or cat.startswith("L") or cat == "Nd"):
            break
        has_letter = has_letter or char == "_" or cat.startswith("L")
        index -= 1
    if index < len(doc):
        return None if not has_letter else ("selector" if index > 0 and doc[index - 1] == "." else "identifier")
    return "selector" if doc.endswith(".") else None


def trigger_accepts(doc: str, mode: str) -> bool:
    if not doc:
        return False
    byte = doc[-1].encode("utf-8")[-1]
    if not (byte >= 0x80 or byte in b"._" or 0x30 <= byte <= 0x39 or 0x41 <= byte <= 0x5A or 0x61 <= byte <= 0x7A):
        return False
    context = detect_trigger(doc)
    return context == "selector" or (context == "identifier" and mode == "identifier")


def post(state: list[Any], host: str, port: int, path: str, timeout: float,
         text: str) -> tuple[int | None, bytes, float, str | None]:
    if state[0] is None:
        state[0] = http.client.HTTPConnection(host, port, timeout=timeout)
    conn = state[0]
    started = time.perf_counter()
    try:
        conn.request("POST", path, body=text.encode("utf-8"), headers={
            "Content-Type": "text/plain; charset=utf-8", "Accept": "text/plain",
        })
        response = conn.getresponse()
        body = response.read(MAX_RESPONSE_BYTES + 1)
        elapsed = (time.perf_counter() - started) * 1000.0
        if response.will_close or len(body) > MAX_RESPONSE_BYTES:
            conn.close()
            state[0] = None
        if len(body) > MAX_RESPONSE_BYTES:
            return response.status, b"", elapsed, "response too large"
        return response.status, body, elapsed, None
    except (OSError, http.client.HTTPException) as exc:
        if state[0] is not None:
            state[0].close()
            state[0] = None
        return None, b"", (time.perf_counter() - started) * 1000.0, f"{type(exc).__name__}: {exc}"


def replay(
    trace: Trace, encode: Any, *, host: str, port: int, path: str, timeout: float,
    trigger: str, cap: int, adaptive: bool, target_ms: float | None,
) -> dict[str, Any]:
    chunks, valid = layout(trace.prompt, trace.pieces)
    n = len(valid) - 1
    accepted = requests = rounds = draft_rounds = 0
    abstains = errors = transport_errors = 0
    skipped = {"trigger": 0, "utf8": 0, "oversize": 0}
    offered: list[int] = []
    position_accepted: list[int] = []
    response_latency: list[float] = []
    total_wait_ms = 0.0
    consecutive_errors = 0
    connection: list[Any] = [None]
    k = 0
    while k < n:
        rounds += 1
        # the target bonus token after every round needs one token left
        if n - k <= 1:
            k = n
            break
        if not valid[k]:
            skipped["utf8"] += 1
            k += 1
            continue
        text = trace.prompt + "".join(chunks[:k])
        if not trigger_accepts(text, trigger):
            skipped["trigger"] += 1
            k += 1
            continue
        if len(text.encode("utf-8")) > MAX_REQUEST_BYTES:
            skipped["oversize"] += 1
            k += 1
            continue
        status, body, latency_ms, error = post(connection, host, port, path, timeout, text)
        requests += 1
        total_wait_ms += latency_ms
        if status is None:
            transport_errors += 1
            consecutive_errors += 1
            if consecutive_errors >= 3:
                raise RuntimeError(f"sidecar unreachable: {error}")
            k += 1
            continue
        consecutive_errors = 0
        response_latency.append(latency_ms)
        if status == 204:
            abstains += 1
            k += 1
            continue
        if status != 200 or error is not None:
            errors += 1
            k += 1
            continue
        try:
            draft = encode(body.decode("utf-8"))
        except (UnicodeDecodeError, RuntimeError):
            errors += 1
            k += 1
            continue
        if draft:
            draft_rounds += 1
        limit = min(len(draft), n - k - 1, cap)
        matched = 0
        while matched < limit and draft[matched] == trace.tokens[k + matched]:
            matched += 1
        for position in range(limit):
            while len(offered) <= position:
                offered.append(0)
                position_accepted.append(0)
            offered[position] += 1
            if position < matched:
                position_accepted[position] += 1
        accepted += matched
        if adaptive and limit > 0:
            if matched == limit == cap and cap < MAX_ADAPTIVE_CAP:
                cap += 1
            elif matched == 0 and cap > 1:
                cap -= 1
        k += matched + 1
    if connection[0] is not None:
        connection[0].close()

    ordered = sorted(response_latency)
    mean_latency = sum(response_latency) / len(response_latency) if response_latency else None
    share = accepted / n if n else None
    draft_coverage = draft_rounds / rounds if rounds else None
    matched_per_round = accepted / rounds if rounds else None
    matched_per_request = accepted / requests if requests else None
    zero_wait = n / rounds if rounds else None
    sync_speedup = None
    break_even_tokens = None
    break_even_share = None
    if target_ms and rounds:
        denominator = rounds * target_ms + total_wait_ms
        sync_speedup = n * target_ms / denominator if denominator > 0 else None
        break_even_tokens = total_wait_ms / target_ms
        break_even_share = break_even_tokens / n if n else None

    return {
        "name": trace.name,
        "reference_tokens": n,
        "replayed_tokens": k,
        "rounds": rounds,
        "requests": requests,
        "draft_rounds": draft_rounds,
        "accepted": accepted,
        "accepted_token_share": share,
        "draft_coverage": draft_coverage,
        "matched_per_round": matched_per_round,
        "matched_per_request": matched_per_request,
        "abstains": abstains,
        "errors": errors,
        "transport_errors": transport_errors,
        "skipped": skipped,
        "acceptance_by_position": {
            "denominator": "all_offered_this_position",
            "offered": offered,
            "accepted": position_accepted,
            "rate": [position_accepted[i] / count if count else None for i, count in enumerate(offered)],
        },
        "latency_ms": {
            "mean": mean_latency,
            "p95": ordered[min(len(ordered) - 1, math.ceil(0.95 * len(ordered)) - 1)] if ordered else None,
            "responses": len(response_latency),
            "total_http_latency_ms": total_wait_ms,
        },
        "final_cap": cap,
        "throughput": {
            "model": "whole trace; one target step per round; no incremental verification cost",
            "target_ms_per_token": target_ms,
            "zero_lsp_wait_upper_bound_speedup": zero_wait,
            "zero_lsp_wait_upper_bound_counterfactual": True,
            "zero_lsp_wait_upper_bound_note": "sidecar latency fully hidden; not measured async throughput",
            "sync_speedup_estimate": sync_speedup,
            "sync_model": "n*target_ms / (rounds*target_ms + total_http_latency_ms)",
            "break_even_accepted_tokens_total": break_even_tokens,
            "break_even_accepted_token_share": break_even_share,
            "break_even_model": "accepted_total*target_ms >= total_http_latency_ms",
        },
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("traces", nargs="+", metavar="TRACE", help="JSONL trace file(s)")
    parser.add_argument("--gguf", required=True, help="pinned target model GGUF (vocabulary only)")
    parser.add_argument("--llama-lib", help="libllama shared library or directory")
    parser.add_argument("--endpoint", default=ENDPOINT, help=f"sidecar URL (default: {ENDPOINT})")
    parser.add_argument("--trigger", choices=("identifier", "selector"), default="identifier",
                        help="sidecar gate: identifier accepts any identifier prefix; selector requires a '.'")
    parser.add_argument("--cap", type=int, default=3, help="draft tokens evaluated per round")
    parser.add_argument("--adaptive", action="store_true",
                        help=f"grow/shrink cap with full/zero acceptance (max {MAX_ADAPTIVE_CAP})")
    parser.add_argument("--timeout", type=float, default=0.25, help="request timeout in seconds (C++ default 250 ms)")
    parser.add_argument("--target-ms-per-token", type=float, help="ordinary decode latency override")
    args = parser.parse_args(argv)
    try:
        target = args.target_ms_per_token
        if args.cap < 1 or not math.isfinite(args.timeout) or args.timeout <= 0:
            raise ValueError("--cap must be >= 1 and --timeout must be positive")
        if target is not None and (not math.isfinite(target) or target <= 0):
            raise ValueError("--target-ms-per-token must be positive")
        parsed = urlparse(args.endpoint)
        if parsed.scheme != "http" or not parsed.hostname:
            raise ValueError(f"--endpoint must be http://host:port/path: {args.endpoint!r}")
        path = (parsed.path or "/") + (f"?{parsed.query}" if parsed.query else "")
        encode, lib_used = load_vocab(args.gguf, args.llama_lib)
        traces = [trace for file in args.traces for trace in load_traces(file)]
        report = {
            "config": {
                "endpoint": args.endpoint, "trigger": args.trigger, "cap": args.cap,
                "adaptive": args.adaptive, "timeout_s": args.timeout,
                "target_ms_per_token": target, "gguf": args.gguf, "llama_lib": lib_used,
            },
            "traces": [
                replay(trace, encode, host=parsed.hostname, port=parsed.port or 80, path=path,
                       timeout=args.timeout, trigger=args.trigger, cap=args.cap,
                       adaptive=args.adaptive, target_ms=target)
                for trace in traces
            ],
        }
        sys.stdout.write(json.dumps(report, indent=2) + "\n")
        return 0
    except (ValueError, TypeError, KeyError, RuntimeError, OSError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
