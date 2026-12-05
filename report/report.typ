#set document(title: "Can gopls accelerate Inkling decoding?", description: "A paired evaluation of LSP-assisted speculative decoding on Go source")
#set page(paper: "a4", margin: (x: 20mm, top: 20mm, bottom: 19mm), numbering: "1 / 1")
#set text(size: 10.4pt)
#set par(leading: 0.64em)
#show heading: set text(fill: rgb("155962"))
#set heading(numbering: none)
#let live = json("trials.json")
#let replay = json("replay.json")
#let modes = ("none", "dspark", "ngram", "lsp", "lsp+dspark", "lsp+ngram+dspark")
#let labels = ("Ordinary", "DSpark", "N-gram", "LSP", "LSP + DSpark", "LSP + N-gram + DSpark")
#let num(x, digits: 1) = str(calc.round(x, digits: digits))
#let total(a, key) = a.map(r => r.at(key)).sum()
#let sel(m) = live.filter(r => r.mode == m)
#let rate(a) = total(a,"tokens") * 1e6 / total(a,"decode_us")
#let median3(a) = a.sorted().at(1)
#let scheduling = json("scheduling.json")
#let scheduled(m) = scheduling.filter(r => r.mode == m)
#let schedules = (("none", "Ordinary"), ("lsp", "Blocking LSP"), ("lsp-async", "Nonblocking LSP"), ("lsp-wait8", "LSP, 8 ms wait"), ("dspark", "DSpark"), ("lsp+dspark", "Blocking LSP + DSpark"), ("lsp-async+dspark", "Nonblocking LSP + DSpark"))
#let tab(head, rows) = {
  set text(size: 9pt)
  table(columns: head.len(), align: (x, y) => if x == 0 { left } else { right }, inset: (x: 5pt, y: 4pt), stroke: none,
    fill: (x,y) => if y == 0 { rgb("e1eded") } else if calc.even(y) { rgb("f4f6f6") },
    table.header(..head.map(c => strong(c))), ..rows.flatten())
}

#text(size: 24pt, weight: "bold")[Can gopls accelerate Inkling decoding?]

#import "fidelity.typ": fidelity
#fidelity(tab, num)
#include "method.typ"
#pagebreak()
#import "indexed.typ": results
#results(tab, num, rate, total)
#import "index-ablation.typ": ablations
#ablations(tab, num)
= Earlier experiment: per-round gopls requests

*Nonblocking gopls was faster than waiting for completions, but did not establish a speedup over decoding without gopls.* Across four Go prompts and three repetitions, nonblocking LSP beat blocking LSP in every pair with consistent timers (11/11, median 1.20x). Against ordinary decoding its median paired rate was 0.99x. With DSpark as fallback it was also 0.99x versus DSpark alone. All 84 greedy continuations matched their ordinary reference token for token.


= Measured scheduling comparison
The C++ adapter sends at most one request at a time. Blocking LSP waits for its reply. Nonblocking LSP immediately takes an ordinary step or falls back to DSpark. The 8 ms variant waits once at launch, using the earlier median gopls latency (7.8 ms) as its budget. It polls without waiting on later rounds.

#tab(([Schedule], [Paired rate¹], [Valid pairs], [Raw pooled tokens/s], [Start-to-exit tokens/s], [Batches]), schedules.map(((m, label)) => {
 let a=scheduled(m); let ref=scheduled(if m.contains("dspark") {"dspark"} else {"none"})
 let ratios=a.map(r=>{let q=ref.find(q=>q.prompt==r.prompt and q.repeat==r.repeat); if r.timing_consistent and q.timing_consistent {q.decode_us/r.decode_us}}).filter(v=>v!=none).sorted()
 let n=ratios.len(); let med=(ratios.at(calc.floor((n - 1)/2))+ratios.at(calc.floor(n/2)))/2
 (label,num(med,digits:2)+"x",str(n)+"/12",num(rate(a),digits:2),num(total(a,"tokens")/total(a,"wall_s"),digits:2),str(total(a,"rounds")))
}))

¹Median throughput ratio versus the same prompt and repetition without LSP: ordinary for the first four rows, DSpark for the last three. A pair is valid if both reported decode durations fit inside the corresponding start-to-exit duration. Raw pooled rates retain *all* 576 tokens per row (48 tokens × four prompts × three repetitions). Mode order was shuffled within blocks (seed 42), except for the initial ordinary reference. Start-to-exit includes loading, sidecar warmup and the final request drain.

== Four inconsistent timing samples
In one nonblocking LSP + DSpark run the engine reported 239.92 seconds in a verification batch, but the parent measured only 7.38 seconds for the whole run. Three other runs, including ordinary and blocking LSP, had the same inconsistency. The engine uses `CLOCK_MONOTONIC`; Python on this Mac uses `mach_absolute_time()` for the outer timer. These readings cannot establish a 240-second compute stall. The raw pooled rates expose the discrepancy; use the paired rates for comparison. Even retaining every sample, the median nonblocking / blocking ratio was 1.22x.

A separate check on the affected prompt used a shorter 24-token horizon, three repetitions and shuffle seed 73. Median throughput was 37.36 tokens/s with DSpark and 36.81 with nonblocking LSP + DSpark. All nine runs, including ordinary controls, matched their reference. This check does not replace the 48-token results.

#pagebreak()
= Where asynchronous replies went
#tab(([Schedule], [Sent], [No draft], [Diverged], [Consumed], [Offered now / later], [Other¹]), (2,3,6).map(i=>{
 let (m,label)=schedules.at(i); let a=scheduled(m).map(r=>r.async)
 (label,str(total(a,"requests")),str(total(a,"abstain")),str(total(a,"diverged")),str(total(a,"exhausted")),str(total(a,"offered_same"))+" / "+str(total(a,"offered_rebased")),str(total(a,"unconsumed")+total(a,"errors")))
}))

¹“Other” includes transport errors and requests still outstanding at generation end. “Consumed” means the target wrote the entire suggestion before verification. “Offered later” counts replies with a matching byte prefix and at least one token left to verify. Reply counts here are LSP only and do not depend on either timer.

Most replies did not yield a draft, even when request latency was off the decoding path. Without DSpark, 153 of 204 requests abstained. Of the 48 nonempty replies classified during decoding, 19 diverged, nine were already consumed, and 20 still had tokens to offer. Those 20 drafts matched just 16 tokens over 576 output tokens. With DSpark moving the cursor several tokens per round, only three of 85 requests produced a usable remainder. DSpark took 159 target batches with or without the asynchronous service.

== Why the timing policy matters
For the blocking LSP policy, 30 of 48 matched tokens were at the *first* proposed position. On this trace, if the target generates even one correct token while each of those requests is in flight, at most 18 of those original matches remain to save work. This counts the same proposals retrospectively; scheduling changes later cursors and can change which proposals exist. The measured nonblocking total was 16.

Waiting up to 8 ms once at the original cursor recovered some first tokens: 15 replies were offered without rebasing, and 28 tokens matched instead of 16. The target spent 0.98 seconds waiting across 198 launches; the median paired throughput was 0.95x ordinary. A shorter deadline can reduce idle time, but cannot make a one-token suggestion useful after the target has already written it.

These observations motivated the indexed implementation tested at the start of this report: resolving names ahead of generation leaves the first proposed token available for verification.

#pagebreak()
= Original blocking comparison
The earlier experiment also tested n-gram lookup. It ran in a different session. These rates are historical controls, not denominators for the later scheduling or indexing comparisons. All 72 decode timers in this matrix fit within the measured process time.

#tab(([Configuration], [Decode tokens/s], [Relative to ordinary], [Start-to-exit tokens/s]), modes.enumerate().map(((i,m)) => {
 let a=sel(m); (labels.at(i), num(rate(a), digits: 2), num(rate(a)/rate(sel("none")), digits: 2)+"x", num(total(a,"tokens")/total(a,"wall_s"), digits: 2))
}))

Each row pools 576 output tokens: 48 tokens × four prompts × three repetitions. Rates divide total output tokens by total seconds. Decode time starts after prompt submission and includes draft requests, verification, rollback, sampling and output. Start-to-exit also includes engine startup, weight loading, prefill and, where applicable, sidecar startup and warmup. Disk and OS caches were not flushed.

== Median decode tokens/s by source prefix
#tab(([Configuration], [Arithmetic], [Repeated fields], [Selector], [CSV writer]), modes.enumerate().map(((i,m)) => {
 (labels.at(i), ..("arithmetic","repeated","selector","writer").map(p => num(median3(sel(m).filter(r=>r.prompt==p).map(r=>r.tokens*1e6/r.decode_us)))))
}))

Throughput varied substantially during the selector and CSV trials. For the selector, ordinary decoding ranged from 15.2 to 34.8 tokens/s; LSP ranged from 10.4 to 25.6. The higher LSP median in that column does not establish a repeatable advantage. DSpark beat LSP on every matched workload and repetition. Three repetitions measure run-to-run variation on this host, not generalization across repositories.

#pagebreak()
= Which drafts paid for verification?
#tab(([Configuration], [Coverage], [Matched / round], [Verify ms / round], [Engine peak GiB], [Sidecar MiB¹]), modes.enumerate().map(((i,m))=>{
 let a=sel(m); let rss=a.map(r=>r.sidecar_rss_mib).filter(v=>v!=none).sorted();
 (labels.at(i),num(100*total(a,"rounds_drafted")/total(a,"attempts"))+"%",num(total(a,"matched")/total(a,"rounds"), digits: 2), num(total(a,"verify_us")/1000/total(a,"rounds")),num(calc.max(..a.map(r=>r.engine_peak_mib))/1024, digits: 2),if rss.len()>0 {num((rss.at(5)+rss.at(6))/2,digits:0)} else {"n/a"})
}))

Coverage is the fraction of fresh rounds with a nonempty proposal. Matched tokens exclude the target correction or bonus. The round denominator includes checkpoint replays. Verification time covers target batch processing, drafter observation and target sampling; it excludes the proposal request and subsequent rollback. ¹Engine memory is maximum process RSS. Sidecar memory is the median post-decode RSS snapshot summed over the service and descendants. They are different measurements; neither isolates GPU allocations.

== Acceptance by offered position
#tab(([Draft source], [1st], [2nd], [3rd], [4th]), (1,3,4,5).map(i=>{
 let a=sel(modes.at(i)); (labels.at(i),..range(4).map(j=>{
 let pairs=a.map(r=>r.position.at(j,default:(0,0))); str(pairs.map(p=>p.at(0)).sum())+"/"+str(pairs.map(p=>p.at(1)).sum())
 }))
}))

Cells count matched prefixes over all drafts long enough to offer that position, including drafts rejected earlier. N-gram lookup used the default 12-token key and found no proposals in the standalone runs. That result does not exclude a benefit with shorter keys or longer repetitive files.

LSP alone matched 48 draft tokens in 12 runs. It made 234 HTTP requests after warmup, including 225 calls to gopls and three exact-prefix cache hits. Median gopls time was 7.8 ms; the 95th percentile was about 101 ms. Most queries were for bare identifiers: 198 requests yielded 39 nonempty suffixes. Selector positions yielded 12 suffixes from 30 requests. A nonempty suffix can still be wrong for the target.

== Does scheduling change the output?
Controlled tests at temperatures 0 and 0.8 (seed 42) forced 0/3, 1/3 and 3/3 synchronous matches. Separate nonblocking tests returned a suffix that could still be verified, a fully consumed suffix and a divergent suffix. All 12 continuations matched the ordinary 12-token reference for their temperature, and every request contained only committed bytes. LSP alone performed 33 checkpoint replays in the original matrix. These tests exercise rejection and sampler restoration; batched logits can still differ numerically on other runs or backends.

#pagebreak()
= When is a language-server request worth making?
Replay used the *observed ordinary token IDs*, not a tokenization of the completed file. At each eligible cursor it synchronized the prefix, obtained a suffix from live gopls, and used the target GGUF vocabulary to tokenize that suffix. Each simulated round advanced through its matching prefix plus one target token. A separate warm service was used per policy and trace. No future bytes were sent to gopls.

#let policies=("identifier/4/fixed","selector/4/fixed","identifier/1/fixed","identifier/4/adaptive")
#tab(([Trigger / length], [Requests], [Matches], [HTTP wait, ms], [Est. sync¹], [Zero wait¹]), policies.map(p=>{
 let a=replay.filter(r=>r.policy==p); let b=a.map(r=>r.reference_tokens*r.throughput.target_ms_per_token).sum(); let v=a.map(r=>r.rounds*r.throughput.target_ms_per_token).sum(); let w=a.map(r=>r.latency_ms.total_http_latency_ms).sum();
 (p.replace("/", " / "),str(total(a,"requests")),str(total(a,"accepted")),num(w,digits:0),num(b/(v+w),digits:2)+"x",num(b/v,digits:2)+"x")
}))

¹Replay estimates over 192 reference tokens. Each simulated verification round costs one ordinary token step, measured per prompt. The synchronous estimate adds measured HTTP wait. Zero wait assumes perfect overlap with no stale requests. Neither estimate charges for larger verification batches, checkpoints, or sidecar CPU contention.

Restricting gopls to a dot or a partially typed selector cut requests from 78 to 17. It retained 12 of 19 matches. The repeated-field prompt accounted for eight of those 12. The arithmetic control contributed none. A one-token cap threw away some useful suffixes. Growing the cap after full acceptance and shrinking it after an immediate rejection produced 18 matches, one fewer than a fixed cap of four. Cache reuse was too rare in the live matrix to justify a larger cache on these data.

== Testing the most promising boundary live
A second 12-run comparison used only the repeated-field prompt, with the sidecar restricted to selectors. It held the same 48-token horizon, draft cap, model and sampling settings. All four configurations matched the greedy reference in all three repetitions.

#let focused=json("selector.json")
#tab(([Configuration], [Median tokens/s], [Minimum], [Maximum]), (0,3,1,4).map(i=>{
 let a=focused.filter(r=>r.mode==modes.at(i)).map(r=>r.tokens*1e6/r.decode_us).sorted(); (labels.at(i),num(a.at(1),digits:2),num(a.first(),digits:2),num(a.last(),digits:2))
}))

Selectors brought LSP close to ordinary decoding here. Eight matches saved target steps, but six drafted rounds and two checkpoint replays per run consumed most of the benefit. Adding the selector query ahead of DSpark still lost to DSpark alone. A longer locally defined name is a promising *proposal* boundary. This study did not establish an end-to-end LSP advantage over the fastest existing drafter.

#pagebreak()
= Reproducing the experiment
*Engine.* Release build of the fork at upstream `32da68d07783210475f622c2a9ac0dc004b3d570` plus the LSP adapter. Apple M4 Max, 48 GiB unified memory, Metal, Go 1.27.4 and gopls 0.24.0. The runtime disabled unsupported Flash Attention. No model architecture or inference kernel was changed.

*Weights.* Inkling 2 Mini IQ4_NL for every run. The neural drafter was the native three-layer DSpark head, #link("https://huggingface.co/unsloth/Inkling-2-Mini-GGUF/blob/8078d149286eec7193795413b9e0643da6d11fa1/dspark-Inkling-2-Mini-Q8_0.gguf")[Unsloth Q8_0]. SHA-256:
#text(size:8pt)[`target  cbdf3fa9dc50a4124977980f37da4f1fa764b0cfe800d275cd43d26ce2a81af4` \
`draft   3da00cf7c31bbe5662b3c0d373ecf782d74d32ef43990acc158ce60c2add72e0`]

*Prompts.* Three raw prefixes in `examples/lsp-draft/workload` cover arithmetic, a comparison of repeated fields, and a selector on a typed parameter. The Go overlay can see `ledger.go`; Inkling sees only the prompt. The fourth prefix comes from the Go distribution's `encoding/csv/writer.go`, through the first `return errInvalid`. The package contains `reader.go`, which declares the error value. The remainder of `writer.go` was absent. On the selector fixture gopls offered `AccountIdentifier`, but the target continued `entry.Account` and closed the function. Speculation cannot correct that disagreement without changing the target distribution.

*Controls.* Single sequence; context, logical batch and microbatch 1,024; 48 output tokens; temperature 0; seed 42; four draft tokens maximum. Within each prompt the runner reverses mode order on the second repetition. Each LSP run starts a fresh service and warms the package with an unrelated `strings.` overlay. The verifier tests use 12 output tokens and context 512. The matrix uses synchronous HTTP and identifier triggers unless stated otherwise.

== Commands and evidence
From the repository root, build the example and sidecar. Set `MODEL` and `DSPARK` to the GGUF paths above.
#text(size:8.5pt)[```sh
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release -DLLAMA_BUILD_EXAMPLES=ON
cmake --build build --target llama-speculative-simple -j
(cd examples/lsp-draft && go build -o ../../build/bin/lsp-draft .)
E=examples/lsp-draft; B=build/bin
python3 "$E/bench.py" --binary "$B/llama-speculative-simple" --model "$MODEL" \
  --dspark "$DSPARK" --sidecar "$B/lsp-draft" --out experiment-results \
  --tokens 48 --ctx 1024 --cap 4 --repeat 3 \
  --modes none dspark ngram lsp lsp+dspark lsp+ngram+dspark
```]
For CSV, copy `$(go env GOROOT)/src/encoding/csv/reader.go` to an empty module, write the indicated byte prefix to `writer.prefix`, and add `--root DIR --file writer.go --prompt DIR/writer.prefix`. For the focused test select `repeated.prefix` and `--trigger selector`. Run `sweep.py` on the first ordinary trace for each prompt with the same workspace, sidecar and model. `collect.py` exports the per-trial measurements used in the tables.

For the scheduling experiment, keep the same arguments and use `--shuffle-seed 42 --modes none dspark lsp lsp-async lsp-wait8 lsp+dspark lsp-async+dspark`. Run once on the three ledger prefixes and once on CSV, then pass both output directories to `collect.py` to reproduce `scheduling.json`. The nonblocking and bounded-wait options are in the C++ inference adapter; both use the same unmodified Go sidecar.

*Scope.* The tests cover Go continuation on this host. Neither editor-session latency nor performance on other models, languages and hardware was measured.
