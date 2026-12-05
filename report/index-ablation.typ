#let ablations(tab, num) = {
  let med(a) = {let s=a.sorted(); let n=s.len(); (s.at(calc.floor((n - 1)/2))+s.at(calc.floor(n/2)))/2}
  let a=json("index-adaptive.json"); let g(m)=a.filter(r=>r.mode==m); let ref=g("dspark")
  heading[When should an indexed draft displace DSpark?]
  [Static name completion can replace seven promising DSpark tokens with a one-token proposal. The adaptive policy estimates accepted length separately for names and retrieved spans. It updates the estimates *after verification* (weight ¼ for the latest observation). If the expected local yield falls more than 0.75 tokens below the observed fallback yield, it leaves the round to DSpark. For contexts matching at least four prior tokens it also permits ordinary copying without a symbol anchor.]
  tab(([Policy], [Paired vs DSpark], [Pairs faster], [Target batches], [Local matches]), (("dspark", "DSpark"),("index-trust+dspark.min4","Require four tokens"),("index-trust+dspark.min0","Adaptive yield")).map(((m,l))=>{
    let x=g(m); let v=x.map(r=>ref.find(q=>q.repeat==r.repeat and q.prompt==r.prompt).decode_us/r.decode_us)
    (l,num(med(v),digits:3)+"x",if m=="dspark" {"ref."} else {str(v.filter(t=>t>1).len())+"/"+str(v.len())},str(x.map(r=>r.rounds).sum()),str(x.map(r=>if "index" in r {r.index.accepted_tokens} else {0}).sum()))
  }))
  [Twelve 48-token comparisons (six prompts × two repetitions, shuffle seed 79). Adaptive routing took 132 batches to generate 576 tokens, skipped 36 unprofitable local offers and accepted 60 local tokens. It delivered 17.16 pooled tokens/s against 16.88 for DSpark. A 2% paired difference on one machine is too small to establish a general win. On the held-out color prompt DSpark beat both routing variants in both repetitions.]
  heading(level:2)[Separating the symbol index from ordinary copying]
  [The 192-token `image/color` control used *the same* suffix search, verification cap and target. Removing the index and allowing every matching two-token suffix to qualify produced 11.33 median tokens/s. Requiring a symbol anchor yielded 11.85; waiving the anchor after four matching tokens yielded 11.93. Ordinary decoding reached 10.82 and DSpark 17.03. All three repetitions per mode produced identical outputs here. These figures support a modest semantic filtering benefit in this package, not an advantage over its neural drafter.]
  heading(level:2)[Where the measured tuning stopped]
  [On the short repeated-field prompt, caps of 12 and 16 both required 14 batches, and a cap of 24 required 13. Larger batches can cost more per verification. The 24-token cap is a workload-specific option, not the cross-package setting. Changing the local minimum to 1, 4 or 6 did not consistently beat the adaptive yield rule.]
  parbreak()
  [A retrospective check combined draft transitions observed on each of the six *identical*, 48-token continuations. At each cursor it could choose any observed transition or one ordinary token and used dynamic programming to minimize batches. The best fixed policy *for each prompt*, chosen with hindsight, took 65 batches in total. Even choosing among the measured transitions at every cursor took 65. This is a ceiling only on this recorded transition set. It does not bound unseen draft proposals, wall time, or other workloads.]
  parbreak()
  [To reproduce adaptive routing, use `--spec-type lsp,draft-dspark --spec-lsp-index FILE --spec-lsp-index-copy --spec-lsp-trust-match 4 --spec-lsp-index-min 0 --spec-draft-n-max 8`. The compact evidence files are `index-adaptive.json`, `index-threshold.json`, `index-length.json`, `index-tuning.json` and `index-oracle.json`.]
  pagebreak()
}
