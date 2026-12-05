"""Hindsight batch count using only transitions observed on the same greedy continuation."""

import argparse
import json
from pathlib import Path


def analyze(traces):
    baseline = traces['none']
    n = len(baseline['tokens'])
    edges = [{1} for _ in range(n)]
    fixed = {}
    for mode, trace in traces.items():
        # Only native partial rollback: no additional target pass hidden behind an edge.
        if (trace['tokens'], trace['eog']) != (baseline['tokens'], baseline['eog']) or any(r['replay'] for r in trace['rounds']):
            continue
        i = 0
        for r in trace['rounds']:
            if i == n:
                break
            advance = min(n - i, r['matched'] + 1)
            edges[i].add(advance)
            i += advance
        if i != n:
            raise ValueError(f'{mode}: trace does not account for generated tokens')
        fixed[mode] = len(trace['rounds'])
    cost = [0] * (n + 1)
    for i in reversed(range(n)):
        cost[i] = 1 + min(cost[i + step] for step in edges[i])
    return dict(output_tokens=n, batches=fixed, hindsight_batches=cost[0])


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('folders', type=Path, nargs='+')
    result = {}
    for folder in parser.parse_args().folders:
        groups = {}
        for path in folder.glob('*-0-*.trace.jsonl'):
            prefix, mode = path.name.removesuffix('.trace.jsonl').split('-0-', 1)
            groups.setdefault(prefix, {})[mode] = json.loads(path.read_bytes())
        for prefix, group in groups.items():
            result[f'{folder.name}/{prefix}'] = analyze(group)
    print(json.dumps(result, indent=2))
