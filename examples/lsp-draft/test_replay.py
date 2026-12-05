"""Tests for examples/lsp-draft/replay.py (standard library only)."""

from __future__ import annotations

import contextlib
import io
import json
import os
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlparse

sys.path.insert(0, str(Path(__file__).resolve().parent))

import replay


class StubSidecar:
    def __init__(self, responder) -> None:
        owner = self
        self.responder = responder
        self.requests: list[str] = []

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                body = self.rfile.read(length).decode("utf-8")
                owner.requests.append(body)
                status, payload = owner.responder(body)
                self.send_response(status)
                self.send_header("Content-Type", "text/plain; charset=utf-8")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                if payload:
                    self.wfile.write(payload)

            def log_message(self, *args) -> None:
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.server.daemon_threads = True
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.host, self.port = self.server.server_address[:2]

    @property
    def endpoint(self) -> str:
        return f"http://{self.host}:{self.port}/draft"

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *exc_info) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2)


def fixed_responder(text: str):
    def respond(_body: str):
        return 200, text.encode("utf-8")

    return respond


def remaining_responder(prompt: str, generated: str):
    def respond(body: str):
        return 200, generated[len(body) - len(prompt):].encode("utf-8")

    return respond


def make_encode(record: list[str] | None = None):
    def encode(text: str) -> list[int]:
        if record is not None:
            record.append(text)
        return [ord(char) for char in text]

    return encode


def make_trace(prompt: str, generated: str) -> replay.Trace:
    return replay.Trace(
        name="test",
        prompt=prompt,
        tokens=tuple(ord(char) for char in generated),
        pieces=tuple(char.encode("utf-8") for char in generated),
    )


def run(stub: StubSidecar, trace: replay.Trace, encode, **config):
    defaults = {"trigger": "identifier", "cap": 3, "adaptive": False, "target_ms": None}
    defaults.update(config)
    return replay.replay(
        trace, encode, host=stub.host, port=stub.port, path=urlparse(stub.endpoint).path,
        timeout=2.0, **defaults,
    )


def check_invariant(case: unittest.TestCase, result: dict) -> None:
    # every round advances one target token plus any accepted draft tokens
    case.assertEqual(result["rounds"], result["reference_tokens"] - result["accepted"])


class TraceTests(unittest.TestCase):
    def test_loads_jsonl(self) -> None:
        with tempfile.NamedTemporaryFile("w", suffix=".jsonl", delete=False, encoding="utf-8") as handle:
            handle.write('\n{"prompt": "p", "tokens": [1, 2], "pieces": ["41", "42"], "name": "run"}\n')
            path = handle.name
        try:
            traces = replay.load_traces(path)
        finally:
            os.unlink(path)
        self.assertEqual(len(traces), 1)
        self.assertEqual(traces[0].name, "run")
        self.assertEqual(traces[0].tokens, (1, 2))
        self.assertEqual(traces[0].pieces, (b"A", b"B"))

    def test_rejects_short_or_invalid_traces(self) -> None:
        for label, line in {
            "count": '{"prompt": "p", "tokens": [1, 2], "pieces": ["41"]}',
            "hex": '{"prompt": "p", "tokens": [1], "pieces": ["zz"]}',
            "token type": '{"prompt": "p", "tokens": ["x"], "pieces": ["41"]}',
            "json": "{",
        }.items():
            with self.subTest(label):
                with tempfile.NamedTemporaryFile("w", suffix=".jsonl", delete=False, encoding="utf-8") as handle:
                    handle.write(line + "\n")
                    path = handle.name
                try:
                    with self.assertRaises(ValueError):
                        replay.load_traces(path)
                finally:
                    os.unlink(path)


class TriggerTests(unittest.TestCase):
    def test_selector_identifier_detection(self) -> None:
        self.assertEqual(replay.detect_trigger(""), None)
        self.assertEqual(replay.detect_trigger("x = "), None)
        self.assertEqual(replay.detect_trigger("123"), None)
        self.assertFalse(replay.trigger_accepts("123", "identifier"))
        self.assertEqual(replay.detect_trigger("name"), "identifier")
        self.assertEqual(replay.detect_trigger("a1_"), "identifier")
        self.assertEqual(replay.detect_trigger("obj."), "selector")
        self.assertEqual(replay.detect_trigger("obj.pre"), "selector")
        self.assertTrue(replay.trigger_accepts("obj.pre", "identifier"))
        self.assertTrue(replay.trigger_accepts("obj.pre", "selector"))
        self.assertFalse(replay.trigger_accepts("pre", "selector"))

    def test_gate_skips_but_counts_the_round(self) -> None:
        trace = make_trace("x=1", "yzq")
        with StubSidecar(lambda _body: (204, b"")) as stub:
            result = run(stub, trace, make_encode())
        self.assertEqual(result["requests"], 1)
        self.assertEqual(result["abstains"], 1)
        self.assertEqual(result["rounds"], 3)
        self.assertEqual(result["skipped"]["trigger"], 1)
        self.assertEqual(result["draft_rounds"], 0)
        self.assertEqual(result["draft_coverage"], 0.0)
        self.assertEqual(stub.requests, ["x=1y"])
        check_invariant(self, result)


class ReplayTests(unittest.TestCase):
    def test_rounds_bonus_and_offered_positions(self) -> None:
        generated = "return 1\n"
        trace = make_trace("P", generated)
        recorded: list[str] = []
        with StubSidecar(fixed_responder("return 1")) as stub:
            result = run(stub, trace, make_encode(recorded), cap=4, target_ms=10.0)
        self.assertEqual(result["requests"], 3)
        self.assertEqual(result["rounds"], 5)
        self.assertEqual(result["accepted"], 4)
        self.assertEqual(result["replayed_tokens"], len(generated))
        self.assertEqual(result["draft_rounds"], 3)
        self.assertAlmostEqual(result["accepted_token_share"], 4 / 9)
        self.assertAlmostEqual(result["draft_coverage"], 3 / 5)
        self.assertAlmostEqual(result["matched_per_round"], 4 / 5)
        self.assertAlmostEqual(result["matched_per_request"], 4 / 3)
        self.assertEqual(result["skipped"]["trigger"], 1)
        positions = result["acceptance_by_position"]
        self.assertEqual(positions["denominator"], "all_offered_this_position")
        self.assertEqual(positions["offered"], [3, 3, 2, 1])
        self.assertEqual(positions["accepted"], [1, 1, 1, 1])
        self.assertEqual(positions["rate"], [1 / 3, 1 / 3, 1 / 2, 1.0])
        self.assertEqual(recorded, ["return 1"] * 3)
        self.assertEqual(stub.requests, ["P", "Pretur", "Preturn"])
        check_invariant(self, result)
        json.dumps(result)

    def test_matching_token_after_rejection_is_not_accepted(self) -> None:
        with StubSidecar(fixed_responder("xbc")) as stub:
            result = run(stub, make_trace("P", "abcd"), make_encode(), cap=3)
        self.assertEqual(result["acceptance_by_position"]["accepted"], [0, 0, 0])

    def test_last_target_token_is_reserved_for_bonus(self) -> None:
        with StubSidecar(fixed_responder("ab")) as stub:
            result = run(stub, make_trace("P", "ab"), make_encode(), cap=3)
        self.assertEqual(result["requests"], 1)
        self.assertEqual(result["rounds"], 1)
        self.assertEqual(result["accepted"], 1)
        self.assertAlmostEqual(result["accepted_token_share"], 0.5)
        self.assertEqual(result["acceptance_by_position"]["offered"], [1])
        self.assertEqual(result["acceptance_by_position"]["accepted"], [1])
        with StubSidecar(fixed_responder("a")) as stub:
            single = run(stub, make_trace("P", "a"), make_encode())
        self.assertEqual(single["requests"], 0)
        self.assertEqual(single["rounds"], 1)
        self.assertEqual(single["accepted"], 0)
        self.assertEqual(single["throughput"]["zero_lsp_wait_upper_bound_speedup"], 1.0)
        check_invariant(self, single)

    def test_invalid_utf8_boundary_is_skipped_but_counted(self) -> None:
        trace = replay.Trace("utf8", "P", (10, 11, 12), (b"\xc3", b"\xa9", b"x"))
        with StubSidecar(fixed_responder("é")) as stub:
            result = run(stub, trace, make_encode())
        self.assertEqual(result["requests"], 1)
        self.assertEqual(result["rounds"], 3)
        self.assertEqual(result["draft_rounds"], 1)
        self.assertAlmostEqual(result["draft_coverage"], 1 / 3)
        self.assertEqual(result["skipped"]["utf8"], 1)
        self.assertEqual(result["replayed_tokens"], 3)
        self.assertEqual(result["acceptance_by_position"]["offered"], [1])
        self.assertEqual(result["acceptance_by_position"]["accepted"], [0])
        self.assertEqual(stub.requests, ["P"])
        check_invariant(self, result)

    def test_fixed_and_adaptive_caps(self) -> None:
        generated = "abcdefghijklmnopqrstuvwxyz"
        trace = make_trace("P", generated)
        responder = remaining_responder("P", generated)
        with StubSidecar(responder) as stub:
            fixed = run(stub, trace, make_encode(), cap=2)
        self.assertEqual(fixed["requests"], 9)
        self.assertEqual(fixed["rounds"], 9)
        self.assertEqual(fixed["accepted"], 17)
        self.assertEqual(fixed["draft_rounds"], 9)
        self.assertEqual(fixed["draft_coverage"], 1.0)
        self.assertEqual(fixed["final_cap"], 2)
        self.assertEqual(fixed["acceptance_by_position"]["offered"], [9, 8])
        self.assertEqual(fixed["acceptance_by_position"]["accepted"], [9, 8])
        check_invariant(self, fixed)
        with StubSidecar(responder) as stub:
            adaptive = run(stub, trace, make_encode(), cap=2, adaptive=True)
        self.assertEqual(adaptive["requests"], 5)
        self.assertEqual(adaptive["rounds"], 6)
        self.assertEqual(adaptive["accepted"], 20)
        self.assertEqual(adaptive["final_cap"], 7)
        self.assertEqual(adaptive["draft_rounds"], 5)
        self.assertAlmostEqual(adaptive["draft_coverage"], 5 / 6)
        self.assertEqual(adaptive["acceptance_by_position"]["offered"], [5, 5, 4, 3, 2, 1])
        self.assertEqual(adaptive["acceptance_by_position"]["accepted"], [5, 5, 4, 3, 2, 1])
        self.assertGreater(adaptive["accepted"], fixed["accepted"])
        check_invariant(self, adaptive)

    def test_whole_trace_throughput_model(self) -> None:
        trace = make_trace("P", "abcdef")
        with StubSidecar(remaining_responder("P", "abcdef")) as stub:
            result = run(stub, trace, make_encode(), cap=2, target_ms=10.0)
        self.assertEqual(result["requests"], 2)
        self.assertEqual(result["rounds"], 2)
        self.assertEqual(result["accepted"], 4)
        self.assertAlmostEqual(result["accepted_token_share"], 4 / 6)
        self.assertAlmostEqual(result["draft_coverage"], 1.0)
        self.assertAlmostEqual(result["matched_per_round"], 2.0)
        self.assertAlmostEqual(result["matched_per_request"], 2.0)
        self.assertEqual(result["acceptance_by_position"]["offered"], [2, 2])
        self.assertEqual(result["acceptance_by_position"]["accepted"], [2, 2])
        throughput = result["throughput"]
        total_wait = result["latency_ms"]["total_http_latency_ms"]
        self.assertAlmostEqual(throughput["zero_lsp_wait_upper_bound_speedup"], 6 / 2)
        self.assertAlmostEqual(
            throughput["sync_speedup_estimate"], 6 * 10.0 / (2 * 10.0 + total_wait)
        )
        self.assertAlmostEqual(throughput["break_even_accepted_tokens_total"], total_wait / 10.0)
        self.assertAlmostEqual(throughput["break_even_accepted_token_share"], total_wait / 60.0)
        self.assertTrue(throughput["zero_lsp_wait_upper_bound_counterfactual"])
        self.assertIn("not measured async throughput", throughput["zero_lsp_wait_upper_bound_note"])
        self.assertEqual(result["latency_ms"]["responses"], 2)
        check_invariant(self, result)

    def test_http_error_still_counts_a_round(self) -> None:
        trace = make_trace("P", "abc")
        with StubSidecar(lambda _body: (503, b"busy")) as stub:
            result = run(stub, trace, make_encode(), cap=2)
        self.assertEqual(result["requests"], 2)
        self.assertEqual(result["rounds"], 3)
        self.assertEqual(result["errors"], 2)
        self.assertEqual(result["accepted"], 0)
        self.assertEqual(result["replayed_tokens"], 3)
        self.assertEqual(result["matched_per_request"], 0.0)
        check_invariant(self, result)


REPO_ROOT = Path(__file__).resolve().parents[2]
GGUF = REPO_ROOT / "tests" / "data" / "ggml-vocab-deepseek-coder.gguf"
LLAMA_LIB = next(
    (p for p in (REPO_ROOT / "build" / "bin" / "libllama.dylib",
                 REPO_ROOT / "build-lsp" / "bin" / "libllama.dylib") if p.is_file()),
    REPO_ROOT / "build" / "bin" / "libllama.dylib")


@unittest.skipUnless(GGUF.is_file() and LLAMA_LIB.is_file(), "pinned GGUF and libllama build are not available")
class CliIntegrationTests(unittest.TestCase):
    def test_cli_replays_with_real_vocabulary(self) -> None:
        encode, _ = replay.load_vocab(str(GGUF), str(LLAMA_LIB))
        self.assertEqual(encode(""), [])
        probes = [text for text in ("a", "b", "x", "q", "_") if len(encode(text)) == 1]
        if len(probes) < 2:
            self.skipTest("vocabulary has too few single-token ASCII probes")
        first, second = probes[0], probes[1]

        with StubSidecar(fixed_responder(first)) as stub, tempfile.TemporaryDirectory() as tmp:
            trace = Path(tmp) / "trace.jsonl"
            trace.write_text(
                json.dumps({
                    "prompt": "p",
                    "tokens": encode(first) + encode(second),
                    "pieces": [first.encode().hex(), second.encode().hex()],
                }) + "\n",
                encoding="utf-8",
            )
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                code = replay.main([
                    str(trace), "--gguf", str(GGUF), "--llama-lib", str(LLAMA_LIB),
                    "--endpoint", stub.endpoint, "--target-ms-per-token", "10",
                ])
        self.assertEqual(code, 0)
        report = json.loads(out.getvalue())
        self.assertEqual(report["config"]["trigger"], "identifier")
        entry = report["traces"][0]
        self.assertEqual(entry["requests"], 1)
        self.assertEqual(entry["rounds"], 1)
        self.assertEqual(entry["accepted"], 1)
        self.assertAlmostEqual(entry["accepted_token_share"], 0.5)
        self.assertAlmostEqual(entry["draft_coverage"], 1.0)
        self.assertEqual(entry["acceptance_by_position"]["offered"], [1])
        self.assertEqual(stub.requests, ["p"])
        check_invariant(self, entry)


if __name__ == "__main__":
    unittest.main()
