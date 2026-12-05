"""Check first-token rejection, partial acceptance and full acceptance against a target-only trace."""

import argparse
import json
import os
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
import subprocess
import tempfile
import threading


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--binary', type=Path, required=True)
    p.add_argument('--model', type=Path, required=True)
    p.add_argument('--temp', default='0')
    p.add_argument('--async-lsp', action='store_true', help='check late text replies against the committed cursor')
    p.add_argument('--index', action='store_true', help='force rejection, partial and full acceptance through local rollback slots')
    args = p.parse_args()
    prompt = Path(__file__).with_name('workload') / ('repeated.prefix' if args.index else 'selector.prefix')
    cmd = [str(args.binary.resolve()), '-m', str(args.model), '-bf', str(prompt), '--no-escape', '-n', '12',
           '-c', '512', '-b', '512', '-ub', '512', '--temp', args.temp, '--seed', '42', '--spec-draft-n-max', '3']
    with tempfile.TemporaryDirectory() as tmp:
        trace = Path(tmp)/'trace.jsonl'

        def run(*options):
            proc = subprocess.run(cmd + list(options), env={**os.environ, 'LLAMA_SPEC_TRACE': str(trace)},
                                  stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            if proc.returncode:
                raise RuntimeError(proc.stdout[-4096:].decode(errors='replace'))
            return json.loads(trace.read_bytes())

        base = run('--spec-type', 'none')
        if len(base['tokens']) < 4 or base['eog']:
            raise RuntimeError('need at least four non-EOG reference tokens')
        if args.index:
            first = bytes.fromhex(base['pieces'][0]).decode()
            if not first.isidentifier():
                raise RuntimeError('expected identifier as the first sampled token for this fixture')
            for label, name, matches, partial in [('reject', 'ZzzUnrelated', 0, True),
                                                   ('partial', first + 'Identifier', 1, True),
                                                   ('full', first, 1, False)]:
                index = Path(tmp)/'index.json'
                # The fixture ends in right.Trans; only bytes after Trans are drafted.
                index.write_text(json.dumps({'receivers': {'right': ['Trans' + name]}, 'names': []}))
                trial = run('--spec-type', 'lsp', '--spec-lsp-index', str(index))
                r = trial['rounds'][0]
                if (r['matched'] != matches or (r['draft'] > matches) != partial
                        or trial['rollback_slots'] < r['draft'] or any(x['replay'] for x in trial['rounds'])
                        or (trial['tokens'], trial['eog']) != (base['tokens'], base['eog'])):
                    raise AssertionError(f'{label}: {r}, slots={trial["rollback_slots"]}')
                print(f'{label}: accepted {matches}/{r["draft"]}, 12 identical target tokens, no checkpoint replay')
            return
        good = base['tokens'][:3]
        wrong = next(t for t in base['tokens'] if t not in good[:2])
        options = ['--spec-type', 'lsp']
        if args.async_lsp:
            options.append('--spec-lsp-async')
            pieces = [bytes.fromhex(p) for p in base['pieces']]
            cases = [('rebase', b''.join(pieces), None), ('consumed', pieces[0], 0), ('diverged', b'__other__', 0)]
            content_type = 'text/plain'
        else:
            cases = [(label, json.dumps(draft).encode(), matched) for label, draft, matched in
                     [('reject', [wrong]*3, 0), ('partial', [good[0], wrong, wrong], 1), ('full', good, 3)]]
            content_type = 'application/json'
        for label, proposal, matched in cases:
            seen = []

            class Handler(BaseHTTPRequestHandler):
                def do_POST(self, proposal=proposal):
                    source = self.rfile.read(int(self.headers['Content-Length']))
                    seen.append(source)
                    body = proposal if len(seen) == 1 else b''
                    self.send_response(200 if body else 204)
                    self.send_header('Content-Type', content_type)
                    self.send_header('Content-Length', str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)

                def log_message(self, *args):
                    pass

            with HTTPServer(('127.0.0.1', 0), Handler) as server:
                worker = threading.Thread(target=server.serve_forever, daemon=True)
                worker.start()
                try:
                    trial = run(*options, '--spec-lsp-port', str(server.server_port))
                finally:
                    server.shutdown()
                    worker.join()
            prefix = prompt.read_bytes()
            committed = {prefix}
            for piece in base['pieces']:
                prefix += bytes.fromhex(piece)
                committed.add(prefix)
            if not seen or seen[0] != prompt.read_bytes() or any(s not in committed for s in seen):
                raise AssertionError(f'{label}: sidecar did not see only committed prefixes')
            first = trial['rounds'][0]
            if args.async_lsp:
                offered = sum(r['draft'] for r in trial['rounds'] if not r['replay'])
                accepted = sum(r['matched'] for r in trial['rounds'] if not r['replay'])
                if first['draft'] or (label == 'rebase' and accepted == 0) or (label != 'rebase' and offered != 0):
                    raise AssertionError(f'{label}: unexpected first round {first}, offered={offered}, accepted={accepted}')
            elif (first['draft'], first['matched']) != (3, matched):
                raise AssertionError(f'{label}: unexpected verification result {first}')
            if trial['tokens'] != base['tokens'] or trial['eog'] != base['eog']:
                raise AssertionError(f'{label}: continuation differs from reference')
            print(f'{label}: all {len(base["tokens"])} output IDs identical; all requests used committed source')


if __name__ == '__main__':
    main()
