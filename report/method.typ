= How a completion becomes a draft

Suppose the committed Go source ends in `return entry.`. Another file declares a field named `AccountIdentifier`. gopls can see that declaration. Inkling sees only the prompt and the tokens it has already generated.

#let mth-gray = rgb("52636a")
#let mth-line = 0.5pt + rgb("9aa9ab")
#let mth-box(body, fill: rgb("f5f7f7")) = block(
  width: 100%, inset: (x: 6pt, y: 5pt), radius: 1.5pt,
  stroke: mth-line, fill: fill,
  [#set text(size: 9.4pt); #set par(leading: 0.58em); #body],
)
#let mth-arrow = text(size: 10pt, fill: mth-gray)[#sym.arrow.r]

#block(width: 100%)[
  #grid(columns: (1fr, 12pt, 1fr, 12pt, 1fr), align: horizon, column-gutter: 0pt,
    mth-box[*Committed source* \ `return entry.` \ Look up `entry` in the index built by gopls, or query the live sidecar in the HTTP experiment.],
    align(center + horizon)[#mth-arrow],
    mth-box[*Append-only proposal* \ `AccountIdentifier` \ The engine tokenizes the proposed suffix as `Account` and `Identifier`.],
    align(center + horizon)[#mth-arrow],
    mth-box[*One target batch* \ Predict after `entry.`, then after `entry.Account`, then after the full field. Sample in that order.],
  )
  #v(3pt)
  #mth-box(fill: rgb("eef4f3"))[
    *If all tokens match:* the target chooses `Account`, then `Identifier`. Commit both and sample one more token from the last position in the batch. The repeated-field trace contains this pair on `left.`.
  ]
  #v(2pt)
  #mth-box[
    *If the second token differs:* the target chooses `Account`, then a newline. Keep `Account` and the target's newline. Discard `Identifier` and all predictions that depended on it. The indexed implementation rolls back to the accepted position in its recurrent slots. The older checkpoint path restores and replays. The selector trace actually continued with `entry.Account` and a newline.
  ]
]
#v(1pt)
#text(size: 8.5pt)[*Figure 1.* The two branches show how verification works, using token pieces from the ordinary traces. Without a draft the target samples one token per batch. A language-server response never commits a token.]


== What changes when the request runs in the background?
Blocking decoding waits at `entry.`. Nonblocking decoding sends the same committed bytes to gopls, then takes an ordinary step (or uses DSpark). At the next draft decision it polls the single outstanding request. If a reply is ready, the engine compares the bytes written since the request with the start of the proposed suffix.

#block(width: 100%)[
    #set text(size: 9.4pt)
    #table(
      columns: (45pt, 1fr, 1fr, 1.45fr),
      stroke: none,
      inset: (x: 4pt, y: 3.5pt),
      align: left + horizon,
      table.header([], [Send request], [While gopls runs], [Next decision]),
      table.cell(colspan: 4, fill: rgb("eef4f3"))[*A. The reply still has a usable suffix*],
      [Target], [`entry.`], [`Account`], [Try `Identifier` in the verifier.],
      [gopls], [Start lookup], [Return `AccountIdentifier`], [Strip the 7 committed bytes `Account`.],
      table.cell(colspan: 4, fill: rgb("faf1f0"))[*B. The two continuations diverged*],
      [Target], [`entry.`], [`Account` then `\n`], [Continue decoding; no rollback.],
      [gopls], [Start lookup], [Return `AccountIdentifier`], [Discard: newline does not match `I`.],
      table.cell(colspan: 4, fill: rgb("f2f4f4"))[*C. The target already finished the suggestion*],
      [Target], [`left.`], [`Account` then `Identifier`], [Continue decoding; no tokens saved.],
      [gopls], [Start lookup], [Return `AccountIdentifier`], [Nothing remains to verify.],
    )
]
#v(1pt)
#text(size: 8.5pt)[*Figure 2.* Illustrative reply timings for the same observed field name. Only case A can save a future target step, and only if the remaining token passes verification.]

There are two distinct failure costs. Discarding a late reply costs a gopls request but no target verification batch. Rejecting a draft *after* verification also costs target computation and can require checkpoint replay. The bounded-wait experiment trades a short pause at the original cursor for a chance to verify the whole field name.
