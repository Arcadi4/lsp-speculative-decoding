#let fidelity(tab, num) = {
  let cap=json("index-cap2.json");let chunk=json("index-chunk.json")
  let med(a)={let s=a.sorted();let n=s.len();(s.at(calc.floor((n - 1)/2))+s.at(calc.floor(n/2)))/2}
  let tuned=json("index-cap2-routing.json")
  let sets=((cap,"index-span","Indexed, 2 tokens"),(cap,"empty-span","Same search, no symbols"),(cap,"dspark","DSpark, 2 tokens"),(cap,"index-trust+dspark","Index + DSpark, fixed"),(tuned,"index-trust+dspark.min0","Index + DSpark, adaptive"),(chunk,"index-chunk","16-token lookup, 2-token checks"))
  let pairs(d,m,p:none)={let a=d.filter(r=>r.mode==m and (p==none or r.prompt==p));a.map(r=>{let b=d.find(q=>q.mode=="none" and q.repeat==r.repeat and q.prompt==r.prompt);(r,b)})}
  let good(x)=x.filter(v=>v.first().greedy_equal and v.first().timing_consistent and v.last().timing_consistent)
  let speed(x)={if x.len()>0 {num(med(x.map(v=>v.last().decode_us/v.first().decode_us)),digits:2)+"x"} else {"n/a"}}
  [*The fastest tested hybrid that matched every 192-token greedy reference used a prebuilt gopls index, DSpark fallback and a two-token cap.* In its matched routing experiment it produced 39.78 tokens/s versus 28.59 for ordinary decoding (median paired gain 1.42x, 12/12 outputs identical). It was 1.07x DSpark alone on the ten pairs where DSpark also matched. The gain over ordinary decoding repeated across runs; the incremental gain over DSpark depended on workload and routing.]
  heading[Throughput on identical 192-token continuations]
  tab(([Configuration], [Equal runs / all], [Paired decode speed¹], [Eligible pairs]),sets.map(((d,m,l))=>{
    let v=pairs(d,m);let valid=good(v);(l,str(v.filter(x=>x.first().greedy_equal).len())+" / "+str(v.len()),speed(valid),str(valid.len()))
  }))
  [¹Median ratio to ordinary decoding in the same block, with the same prompt and target settings. A ratio above 1 means faster decoding. The ratio excludes divergent outputs; the count exposes those exclusions. Do not rank rows with different eligible workloads solely by this statistic. The index was prebuilt. Start-to-exit measurements with a fresh index appear in the setup analysis.]
  heading(level:2)[Where short indexed drafts helped]
  tab(([192-token prefix], [Index vs ordinary], [No symbols vs ordinary], [Chunked vs ordinary]),("arithmetic","repeated","selector","writer","color","token").map(p=>(p,speed(good(pairs(cap,"index-span",p:p))),speed(good(pairs(cap,"empty-span",p:p))),speed(good(pairs(chunk,"index-chunk",p:p))))))
  [Three repetitions per prompt for fixed routing (seed 137); two for adaptive routing (seed 219) and chunking (seed 153). A cap of two gives the verifier at most three rows. Chunking retrieves up to 16 past tokens but verifies at most two at once. It reused 128 tails. A one-token cap fixed the `go/token` mismatch but not the selector mismatch. Full-cap DSpark is reported separately; these DSpark comparisons control for draft width.]
  parbreak()
  let cold=json("index-selected-cold.json");let cg=cold.filter(r=>r.mode=="index-trust+dspark");let wall(m)=med(cg.map(r=>cold.find(q=>q.mode==m and q.repeat==r.repeat).wall_s/r.wall_s))
  [*Cold end-to-end check.* With a fresh index built while model weights loaded, the adaptive hybrid's median start-to-exit throughput on repeated fields was #num(wall("none"),digits:2)x ordinary and #num(wall("dspark"),digits:2)x DSpark. Three repetitions included gopls startup and process exit. This is a cold-start result on one workload.]
  pagebreak()
  heading[Why exact output changed with longer drafts]
  [The original 48-token tests stopped before the first disagreement. On repeated fields, at output position 60 (zero based), the ordinary target selected token 220 (space) and the wide-batch target selected 180478 (` Same`). Plain DSpark, indexed spans and unfiltered copy all exhibited the change. There was no LSP proposal in the indexed round at that position. Earlier batched computation had already changed the target logits.]
  let l=json("index-logits.json")
  tab(([Implementation], [Rows proposed], [Top ID], [Top logit], [Runner-up ID], [Margin]),(("none","Ordinary"),("empty","Empty index"),("index-span","Indexed"),("dspark","DSpark")).map(((m,name))=>{let v=l.at(m);(name,str(v.draft),str(v.top),num(v.top_logit,digits:4),str(v.next),num(v.top_logit - v.next_logit,digits:4))}))
  [With an empty index that never offered a draft, all 192 tokens matched. With full-sized physical microbatches, fixed slot counts of zero (checkpoint replay) and eight (bounded rollback) both reproduced the change. This isolates a dependence on batched inference history, not a gopls token bypassing the target sampler. It does not identify a specific Metal kernel as the cause.]
  heading(level:2)[Shape search, original reference held fixed]
  let shapes=json("index-shapes.json");let rows=shapes.filter(r=>r.mode=="index-span")
  tab(([Draft cap / physical microbatch], [Decode tokens/s], [Matches own reference], [Matches original]),rows.map(v=>{let label=if v.shape.starts-with("shape-cap") {v.shape.slice(9)+" / 1024"} else {"8 / "+v.shape.slice(8)};(label,num(v.decode_tps,digits:2),if v.equal {"yes"} else {"no"},if v.original_equal {"yes"} else {"no"})}))
  [Reducing the *physical microbatch* also changes prompt prefill. At one row, indexed verification reproduced the single-row reference in both runs, at about 20 tokens/s versus 39 for ordinary single-row decoding. That reference itself differed from the original. Shortening only the *proposal*, keeping the original prefill, recovered all 192 original tokens at caps one and two on this fixture. The confirmation matrix on the preceding page tests the two-token choice independently on all six prefixes.]
  parbreak()
  let sample=json("index-cap2-sampled.json")+json("index-chunk-sampled.json");let checked=sample.filter(r=>r.mode!="none")
  let sampled=json("index-selected-sampled.json").filter(r=>r.mode=="index-trust+dspark")
  [*Sampling check.* At temperature 0.8 (seed 42), #checked.filter(r=>r.greedy_equal).len()/#checked.len() index-only runs on ledger prompts and #sampled.filter(r=>r.greedy_equal).len()/6 adaptive hybrid runs across all six prompts matched their 192-token ordinary reference, including EOG. Forced zero, partial and full acceptance each matched the 12-token reference at both temperatures with bounded rollback and no checkpoint replay. A different sampled continuation does not establish lower code quality or distributional bias. It rules out promising identical seeded output on this backend.]
  pagebreak()
}
