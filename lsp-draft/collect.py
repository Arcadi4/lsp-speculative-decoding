"""Collect portable per-trial measurements from one or more bench.py output directories."""

import json
import re
import sys
from pathlib import Path


def trials(folder):
    for line in (folder / 'results.jsonl').read_text().splitlines():
        result = json.loads(line)
        prompt = Path(result['prompt']).stem
        row = {'prompt': prompt, 'mode': result['mode'], 'repeat': result['repeat']}
        if 'skipped' in result:
            yield {**row, 'skipped': result['skipped']}
            continue
        suffix = f"-{prompt}-{result['repeat']}-{result['mode']}"
        trace_path, = folder.glob('*' + suffix + '.trace.jsonl')
        trace = json.loads(trace_path.read_bytes())
        rounds = trace['rounds']
        attempts = [r for r in rounds if not r['replay']]
        cap = max((r['draft'] for r in attempts), default=0)
        position = [[sum(r['matched'] > i for r in attempts), sum(r['draft'] > i for r in attempts)] for i in range(cap)]
        sidecar = []
        log = trace_path.with_name(trace_path.name.replace('.trace.jsonl', '.sidecar.log'))
        if result['mode'].startswith(('index', 'empty')):
            engine_log = trace_path.with_name(trace_path.name.replace('.trace.jsonl', '.log'))
            counters, = re.findall(r'lsp_index ((?:\w+=\d+[ \t]*)+)', engine_log.read_text())
            row['index'] = {k: int(v) for k, v in re.findall(r'(\w+)=(\d+)', counters)}
            row['index_build_s'] = result['index_build_s']
            row['index_cold'] = result.get('index_cold', False)
        if 'rollback_slots' in trace:
            row['rollback_slots'] = trace['rollback_slots']
        if 'async' in result['mode'] or 'wait8' in result['mode']:
            engine_log = trace_path.with_name(trace_path.name.replace('.trace.jsonl', '.log'))
            counters, = re.findall(r'lsp_async ((?:\w+=\d+[ \t]*)+)', engine_log.read_text())
            row['async'] = {k: int(v) for k, v in re.findall(r'(\w+)=(\d+)', counters)}
        if log.exists():
            requests = [s for s in log.read_text().splitlines() if 'draft bytes=' in s]
            for line in requests[1:]:  # exclude the deliberate warmup request
                kv = dict(re.findall(r'(\w+)=([^ ]+)', line))
                sidecar.append({'trigger': kv['trigger'], 'cache': int(kv['cache']), 'lsp_us': int(kv['lsp_us']),
                                'total_us': int(kv['total_us']), 'outcome': kv['outcome']})
        yield {**row, 'tokens': len(trace['tokens']), 'decode_us': trace['decode_us'], 'wall_s': result['wall_s'],
               'max_verify_us': max((r['verify_us'] for r in rounds), default=0),
               'timing_consistent': trace['decode_us'] <= result['wall_s'] * 1e6,
               'rounds': len(rounds), 'rounds_drafted': sum(r['draft'] > 0 for r in attempts), 'attempts': len(attempts),
               'matched': sum(r['matched'] for r in attempts), 'position': position,
               'verify_us': sum(r['verify_us'] for r in rounds), 'engine_peak_mib': result['engine_peak_rss_mib'],
               'sidecar_rss_mib': result.get('sidecar_tree_rss_mib'), 'greedy_equal': result['greedy_equal'], 'sidecar': sidecar}


if __name__ == '__main__':
    if len(sys.argv) < 2:
        sys.exit('usage: collect.py BENCH_DIR [BENCH_DIR ...] > trials.json')
    json.dump([r for path in sys.argv[1:] for r in trials(Path(path))], sys.stdout, separators=(',', ':'))
    print()
