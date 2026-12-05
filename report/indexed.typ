#let results(tab, num, rate, total) = {
  let trials=json("indexed.json")
  let med(v) = {let a=v.sorted(); let n=a.len(); (a.at(calc.floor((n - 1)/2))+a.at(calc.floor(n/2)))/2}
  let series=("none", "ngram", "dspark", "index-span", "index-span+dspark", "empty+ngram+dspark", "index-span+ngram+dspark")
  let labels=("Ordinary", "N-gram", "DSpark", "Indexed", "Indexed + DSpark", "N-gram + DSpark¹", "Indexed + N-gram + DSpark")
  let group(m,p:none) = trials.filter(r=>r.mode==m and (p==none or r.prompt==p))
  let paired(a,b,wall:false) = {let ratios=(); for r in a {let q=b.find(v=>v.prompt==r.prompt and v.repeat==r.repeat); if wall or (q.timing_consistent and r.timing_consistent) {ratios.push(if wall {q.wall_s/r.wall_s} else {q.decode_us/r.decode_us})}}; ratios}
  let all=group("index-span"); let a=med(paired(all,group("none"))); let b=med(paired(all,group("dspark")))
  [*Indexing gopls results before generation removes the per-token request.* Across six Go prefixes the local indexed decoder ran at #num(a,digits:2)x ordinary throughput and #num(b,digits:2)x DSpark throughput (median matched run). The comparisons below separate the indexed contribution from neural speculation and ordinary copying.]
  heading[Live decoding with a local index]
  tab(([Configuration], [Pooled tokens/s], [Paired vs ordinary], [Batches], [Index matches²]), series.enumerate().map(((i,m))=>{
    let g=group(m); (labels.at(i),num(rate(g),digits:2),num(med(paired(g,group("none"))),digits:2)+"x", str(total(g,"rounds")), if g.first().keys().contains("index") {str(g.map(r=>r.index.accepted_tokens).sum())} else {"n/a"})
  }))
  [¹The no-index combined control loads an empty index; it uses the same fast rollback and fallback order. ²Accepted tokens attributed to the local index by the verifier. This includes prior-token retrieval when an indexed name anchors a copied span. It is not a count of new tokens supplied by gopls.]
  heading(level:2)[Median decode throughput by workload (tokens/s)]
  let workloads=("arithmetic","repeated","selector","writer","color","token")
  tab(([Policy], [Loop], [Fields], [Selector], [CSV], [Color], [Position]), (0,1,2,3,4,5,6).map(i=>{
    (labels.at(i),..workloads.map(p=>num(med(group(series.at(i),p:p).map(r=>r.tokens*1e6/r.decode_us)))))
  }))
  [Each configuration generated 48 tokens per prompt, three repetitions (864 tokens). Trials used Inkling IQ4_NL, greedy sampling, seed 42, context and batch 1,024, and a cap of eight draft tokens. The n-gram key was four tokens instead of the original 12, so the control could exploit short repeated Go expressions. Each block shuffled mode order with seed 67, except for the initial ordinary reference. All policies used the same binary and sampler.]
  pagebreak()
  heading[Which changes saved target work?]
  [*Index once.* gopls resolves visible members against an overlay made from the exact prompt and the package on disk. The producer records receiver-to-member lists and package names. The C++ adapter then runs without HTTP. Short-declared or newly generated receiver bindings are not generally available in this static index. A stale name can waste verification work, but cannot force the output.]
  block(inset:8pt,stroke:0.5pt+gray)[
    *Example: repeated fields.* The prompt already contains `left.AccountIdentifier != right.AccountIdentifier`. After a matching prefix reappears, lookup recognizes `left.` or `right.` as an indexed receiver. It can propose several *actual token IDs* from that prior expression, including punctuation and the other receiver. If the target instead chooses `<`, only the matching prefix and the target's `<` are committed. A failed name completion is not retried as the same word grows.
  ]
  [*Copy enough to amortize verification.* On the repeated-field tuning prompt, copying the rest of a previous line after an identifier took 36 target batches for 48 tokens. Longest-suffix retrieval with an indexed symbol in the matched or proposed text took 18, 15 and 14 batches at caps 4, 8 and 12. At cap 8, the four-token-key n-gram control took 19. Eight was fixed for the comparison before running the two new packages; raising it to 12 had saved only one additional batch on the tuning prompt.]
  parbreak()
  [*Avoid full checkpoint replay.* The pinned engine already provides recurrent rollback slots for Inkling. Requesting bounded rollback for the indexed drafter lets the verifier discard rejected state without copying and replaying a full target checkpoint. The draft is capped to the available rollback depth. Unsupported models keep the existing checkpoint path. The decode timer now synchronizes prefill and uses a monotonic C++ steady clock. Do not compare absolute rates directly with older sessions.]
  parbreak()
  let builds=all.filter(r=>r.repeat==0).map(r=>r.index_build_s*1000)
  let cold=json("index-cold.json");let coldg(m)=cold.filter(r=>r.mode==m)
  [*Charge for setup.* Median offline index build time across the six prompts was #num(med(builds),digits:0) ms. The main table measures decoding with that index already built. A separate cold-start comparison on repeated fields pipes a newly built index into the engine while weights load. Median paired *start-to-exit* throughput was #num(med(paired(coldg("index-span"),coldg("none"),wall:true)),digits:2)x ordinary and #num(med(paired(coldg("index-span+dspark"),coldg("dspark"),wall:true)),digits:2)x DSpark with neural fallback. This includes gopls startup; OS caches were not flushed.]
  parbreak()
  let sampled=json("index-sampled.json");let allrefs=trials+cold+sampled
  [*Output and evidence.* #allrefs.filter(r=>r.greedy_equal).len()/#allrefs.len() runs matched their same-prompt, same-temperature ordinary token sequence and EOG status across the 48-token matrix, cold-start and 32-token temperature-0.8 experiments. The longer tests reported separately are less favorable. The verifier always uses the target sampler; the numerical values of target logits can still depend on batching.]
  parbreak()
  [The new `image/color` and `go/token` prompts come from `holdout.py`. It copies only the target's source prefix and its sibling Go files into an isolated package. `indexed.json`, `index-cold.json`, and `index-sampled.json` contain the per-trial measurements. Reproduce with `bench.py --tokens 48 --cap 8 --ngram-key 4 --shuffle-seed 67 --repeat 3` and the modes listed in the 48-token comparison.]
  pagebreak()
}
