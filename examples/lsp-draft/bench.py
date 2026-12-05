"""Run matched raw-source continuations. POSIX process RSS excludes GPU allocations."""

import argparse
import http.client
import json
import os
import random
import re
import socket
import statistics
import subprocess
import sys
import time
from pathlib import Path


HERE = Path(__file__).resolve().parent
MODES = {"none": "none", "dspark": "draft-dspark", "ngram": "ngram-simple", "lsp": "lsp",
         "lsp+dspark": "lsp,draft-dspark", "lsp+ngram+dspark": "lsp,ngram-simple,draft-dspark",
         "lsp+ngram": "lsp,ngram-simple"}
DEFAULT_MODES = tuple(MODES)
MODES.update({"lsp-async": "lsp", "lsp-async+dspark": "lsp,draft-dspark", "lsp-wait8": "lsp"})
for base in ('index', 'index-copy', 'index-span', 'index-trust', 'index-chunk', 'empty', 'empty-span'):
    for suffix, extra in (('', ''), ('+ngram', ',ngram-simple'), ('+dspark', ',draft-dspark'),
                          ('+ngram+dspark', ',ngram-simple,draft-dspark')):
        MODES[base + suffix] = 'lsp' + extra
MODES['ngram+dspark'] = 'ngram-simple,draft-dspark'


def start_sidecar(args, log, prompt):
    package = re.search(rb'(?m)^package\s+(\w+)', prompt)
    if package is None:
        raise ValueError('Go prompt has no package declaration')
    warm = b'package ' + package[1] + b'\nimport "strings"\nvar _ = strings.'
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        port = s.getsockname()[1]
    proc = subprocess.Popen([args.sidecar, '-root', args.root, '-file', args.file, '-port', str(port),
                             '-trigger', args.trigger], stdout=log, stderr=log)
    try:
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline and proc.poll() is None:
            c = http.client.HTTPConnection('127.0.0.1', port, timeout=10)
            try:
                # Warm the package index on a different overlay, never the measured cursor.
                c.request('POST', '/draft', warm, {'Content-Type': 'text/plain'})
                res = c.getresponse()
                res.read()
                if res.status not in (200, 204):
                    raise RuntimeError(f'sidecar returned HTTP {res.status}')
                return proc, port
            except ConnectionRefusedError:
                time.sleep(.05)
            finally:
                c.close()
        raise RuntimeError('sidecar did not start; see sidecar log')
    except BaseException:
        if proc.poll() is None:
            proc.terminate()
        proc.wait()
        raise


def stats(trace):
    all_rounds = trace['rounds']
    attempts = [r for r in all_rounds if not r['replay']]
    lengths = [r['draft'] for r in attempts]
    ratios = [sum(r['matched'] > i for r in attempts) / sum(n > i for n in lengths)
              for i in range(max(lengths, default=0))]
    return dict(tokens=len(trace['tokens']), decode_tps=len(trace['tokens']) * 1e6 / trace['decode_us'],
                coverage=sum(n > 0 for n in lengths) / len(attempts) if attempts else None,
                matched_per_round=sum(r['matched'] for r in attempts) / len(all_rounds) if all_rounds else None,
                acceptance_by_position=ratios, verification_ms=statistics.mean(r['verify_us'] for r in all_rounds) / 1000 if all_rounds else None,
                rollback_replays=len(all_rounds)-len(attempts))


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--binary', type=Path, required=True)
    p.add_argument('--model', type=Path, required=True)
    p.add_argument('--sidecar', type=Path, required=True)
    p.add_argument('--dspark', type=Path)
    p.add_argument('--out', type=Path, required=True)
    p.add_argument('--root', type=Path, default=HERE/'workload')
    p.add_argument('--file', default='generation.go')
    p.add_argument('--prompt', type=Path, action='append')
    p.add_argument('--modes', nargs='+', choices=MODES, default=DEFAULT_MODES)
    p.add_argument('--shuffle-seed', type=int, help='shuffle each block of modes; retain the first ordinary reference')
    p.add_argument('--trigger', choices=['selector','identifier'], default='identifier')
    p.add_argument('--tokens', type=int, default=64)
    p.add_argument('--ctx', type=int, default=1024)
    p.add_argument('--cap', type=int, default=8)
    p.add_argument('--index-min', type=int, default=1, help='minimum proposal length for local semantic lookup')
    p.add_argument('--index-grid', type=int, nargs='+', help='interleave minimum-length variants for indexed modes')
    p.add_argument('--rollback-slots', type=int, help='fix the target recurrent-state layout for all modes')
    p.add_argument('--ubatch', type=int, help='physical microbatch for both target and reference (default: ctx)')
    p.add_argument('--cold-index', action='store_true', help='build an uncached gopls index concurrently with each engine load')
    p.add_argument('--ngram-key', type=int, default=12)
    p.add_argument('--temp', type=float, default=0)
    p.add_argument('--repeat', type=int, default=3)
    args = p.parse_args()
    args.out.mkdir(parents=True, exist_ok=False)
    summary = args.out/'results.jsonl'
    prompts = args.prompt or sorted(args.root.glob('*.prefix'))
    if not prompts or not 0 < args.tokens < args.ctx or args.repeat < 1:
        p.error('need prompts and 0 < tokens < ctx, repeat >= 1')
    if 'none' not in args.modes:
        p.error('include none as the equivalence reference')
    args.sidecar = args.sidecar.resolve()
    policies = {m: (m, args.index_min) for m in args.modes}
    if args.index_grid:
        if not all(0 <= n <= 64 for n in args.index_grid):
            p.error('index-grid lengths must be in 0..64')
        for m in dict.fromkeys(args.modes):
            if m.startswith('index'):
                del policies[m]
                policies.update({f'{m}.min{n}': (m, n) for n in args.index_grid})
    order = random.Random(args.shuffle_seed)
    for j, prompt in enumerate(prompts):
        index = args.out / f'{j}-{prompt.stem}.index.json'
        index_build_s = 0.0
        if not args.cold_index and any(m.startswith('index') for m in args.modes):
            tic = time.monotonic()
            with prompt.open('rb') as source, index.open('wb') as out, index.with_suffix('.log').open('wb') as log:
                subprocess.run([args.sidecar, '-index', '-root', args.root, '-file', args.file],
                               stdin=source, stdout=out, stderr=log, check=True)
            index_build_s = time.monotonic() - tic
        empty = args.out / 'empty.json'
        if any(m.startswith('empty') for m in args.modes):
            empty.write_text('{"receivers":{},"names":[]}')
        reference = None
        for rep in range(args.repeat):
            modes = list(policies)
            if args.shuffle_seed is not None:
                order.shuffle(modes)
            if rep == 0:
                modes.remove('none')
                modes.insert(0, 'none')
            elif args.shuffle_seed is None and rep % 2:
                modes.reverse()
            for policy in modes:
                mode, minimum = policies[policy]
                tag = f'{j}-{prompt.stem}-{rep}-{policy}'
                cmd = [str(args.binary.resolve()), '-m', str(args.model.resolve()), '-bf', str(prompt), '--no-escape',
                       '--temp', str(args.temp), '--seed', '42', '-c', str(args.ctx), '-b', str(args.ctx), '-ub', str(args.ubatch or args.ctx),
                       '-n', str(args.tokens), '--spec-type', MODES[mode], '--spec-draft-n-max', str(args.cap),
                       '--spec-ngram-simple-size-n', str(args.ngram_key), '--spec-ngram-simple-size-m', str(args.cap), '--color', 'off']
                if args.rollback_slots is not None:
                    cmd += ['--spec-rollback-slots', str(args.rollback_slots)]
                result = dict(mode=policy, prompt=str(prompt), repeat=rep)
                if 'dspark' in mode and not args.dspark:
                    result['skipped'] = 'no compatible drafter supplied'
                else:
                    if mode.startswith(('index', 'empty')):
                        path = empty if mode.startswith('empty') else ('/dev/stdin' if args.cold_index else index)
                        cmd += ['--spec-lsp-index', str(path),
                                '--spec-lsp-index-min', str(minimum)]
                        if mode.startswith(('index-copy', 'index-span', 'index-trust', 'index-chunk')):
                            cmd.append('--spec-lsp-index-copy')
                        if mode.startswith(('index-span', 'index-chunk')):
                            cmd.append('--spec-lsp-index-span')
                        if mode.startswith('index-chunk'):
                            cmd += ['--spec-lsp-index-chunk', '2']
                        if mode.startswith(('index-trust', 'empty-span')):
                            cmd += ['--spec-lsp-trust-match', '4' if mode.startswith('index-trust') else '2']
                        result['index_build_s'] = 0 if mode.startswith('empty') else index_build_s
                        result['index_cold'] = args.cold_index and mode.startswith('index')
                    if 'dspark' in mode:
                        cmd += ['-md', str(args.dspark.resolve())]
                    sidecar = None
                    producer = None
                    trace_path = args.out/(tag+'.trace.jsonl')
                    try:
                        with (args.out/(tag+'.log')).open('wb') as log:
                            cold_start = time.monotonic()
                            if result.get('index_cold'):
                                with prompt.open('rb') as source:
                                    producer = subprocess.Popen([args.sidecar, '-index', '-root', args.root, '-file', args.file],
                                                                stdin=source, stdout=subprocess.PIPE, stderr=log)
                            if 'lsp' in mode:
                                with (args.out/(tag+'.sidecar.log')).open('wb') as svc_log:
                                    sidecar, port = start_sidecar(args, svc_log, prompt.read_bytes())
                                cmd += ['--spec-lsp-port', str(port)]
                                if mode.startswith(('lsp-async', 'lsp-wait')):
                                    cmd.append('--spec-lsp-async')
                                if mode == 'lsp-wait8':
                                    cmd += ['--spec-lsp-wait-ms', '8']
                            start = time.monotonic()
                            startup = start - cold_start
                            child = subprocess.Popen(cmd, env={**os.environ, 'LLAMA_SPEC_TRACE': str(trace_path)},
                                                     stdin=producer.stdout if producer else None, stdout=log, stderr=log)
                            if producer:
                                producer.stdout.close()
                            _, status, usage = os.wait4(child.pid, 0)
                            child.returncode = os.waitstatus_to_exitcode(status)
                            if child.returncode:
                                raise RuntimeError(f'{tag} exited {child.returncode}; see {log.name}')
                            if producer and producer.wait():
                                raise RuntimeError(f'{tag} index build failed; see {log.name}')
                            wall = time.monotonic() - cold_start
                            result['sidecar_start_warm_s'] = startup if sidecar else 0.0
                        trace = json.loads(trace_path.read_bytes())
                        if reference is None:
                            reference = trace['tokens'], trace['eog']
                        result.update(stats(trace), greedy_equal=(trace['tokens'], trace['eog']) == reference,
                                      wall_s=wall, wall_tps=len(trace['tokens']) / wall,
                                      engine_peak_rss_mib=usage.ru_maxrss / (1048576 if sys.platform == 'darwin' else 1024),
                                      command=cmd)
                        if sidecar:
                            # Snapshot the sidecar and descendants after decoding. Not a peak.
                            rows = subprocess.check_output(['ps','-axo','pid=,ppid=,rss='], text=True).splitlines()
                            nodes = [list(map(int, row.split())) for row in rows]
                            ids = {sidecar.pid}
                            while True:
                                more = {pid for pid, parent, _ in nodes if parent in ids} - ids
                                if not more:
                                    break
                                ids.update(more)
                            result['sidecar_tree_rss_mib'] = sum(k for pid, _, k in nodes if pid in ids)/1024
                    finally:
                        if producer and producer.poll() is None:
                            producer.terminate()
                            producer.wait()
                        if sidecar:
                            sidecar.terminate()
                            sidecar.wait()
                with summary.open('a') as f:
                    print(json.dumps(result), file=f)
                print(tag, result.get('skipped') or f"{result['decode_tps']:.2f} tok/s; equal={result['greedy_equal']}", flush=True)


if __name__ == '__main__':
    main()
