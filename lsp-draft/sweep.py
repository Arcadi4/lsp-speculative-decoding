"""Replay each ordinary trace with fresh gopls state under four draft policies."""

import argparse
import json
import subprocess
import sys
from pathlib import Path

from bench import HERE, start_sidecar


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('traces', type=Path, nargs='+')
    p.add_argument('--root', type=Path, required=True)
    p.add_argument('--file', default='generation.go')
    p.add_argument('--model', type=Path, required=True)
    p.add_argument('--sidecar', type=Path, required=True)
    p.add_argument('--out', type=Path, required=True)
    args = p.parse_args()
    args.out.mkdir(parents=True, exist_ok=False)
    args.sidecar = args.sidecar.resolve()
    for path in args.traces:
        trace = json.loads(path.read_bytes())
        if any(r['draft'] for r in trace['rounds']):
            raise ValueError(f'{path} contains speculative rounds')
        name = path.name.split('.trace.')[0]
        ms = trace['decode_us'] / (1000 * len(trace['tokens']))
        for trigger, cap, adaptive in [('identifier',4,False), ('selector',4,False), ('identifier',1,False), ('identifier',4,True)]:
            args.trigger = trigger
            tag = f'{name}-{trigger}-{cap}-' + ('adaptive' if adaptive else 'fixed')
            with (args.out/(tag+'.log')).open('wb') as log:
                proc, port = start_sidecar(args, log, trace['prompt'].encode())
                try:
                    cmd = [sys.executable, str(HERE/'replay.py'), str(path), '--gguf', str(args.model),
                           '--endpoint', f'http://127.0.0.1:{port}/draft', '--trigger', trigger, '--cap', str(cap),
                           '--target-ms-per-token', str(ms)] + (['--adaptive'] if adaptive else [])
                    with (args.out/(tag+'.json')).open('wb') as report:
                        subprocess.run(cmd, stdout=report, stderr=log, check=True)
                finally:
                    proc.terminate()
                    proc.wait()


if __name__ == '__main__':
    main()
