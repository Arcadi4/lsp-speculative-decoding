struct common_speculative_impl_lsp_index : public common_speculative_impl {
    common_params_speculative_lsp params;
    common_lsp_index::symbol_index index;

    const llama_vocab * vocab = nullptr;
    int32_t n_vocab = 0;

    llama_token id_bos  = LLAMA_TOKEN_NULL;
    llama_token id_eos  = LLAMA_TOKEN_NULL;
    llama_token id_eot  = LLAMA_TOKEN_NULL;
    llama_token id_sep  = LLAMA_TOKEN_NULL;
    llama_token id_pad  = LLAMA_TOKEN_NULL;
    llama_token id_mask = LLAMA_TOKEN_NULL;

    int32_t index_min = 1;
    double initial_yield = 0;
    double fallback_yield = 0;
    double match_rate[2] = {};
    size_t bid_length = 0;
    size_t skipped_cost = 0;
    llama_tokens tail;
    size_t tail_pos = 0;
    size_t tail_offers = 0;
    llama_token expected_bonus = LLAMA_TOKEN_NULL;

    // committed source of the single supported sequence
    struct seq_state {
        std::string text;      // raw committed bytes, may end in a partial UTF-8 sequence
        size_t n_tokens = 0;   // number of committed tokens represented in text
        bool initial_id_last = false; // raw_prompt already contains the first draft's id_last
        bool valid = false;    // false after a rewind, until begin()
    } state;

    size_t last_trigger = std::string::npos;
    bool rejected = false;
    size_t span_offers = 0;
    size_t span_accepted = 0;
    bool last_span = false;

    // diagnostics, logged once at teardown
    size_t n_draft_calls = 0;
    size_t n_offers = 0;
    size_t n_offer_tokens = 0;
    size_t n_accepted_tokens = 0;
    size_t n_accept_calls = 0;
    size_t n_bare = 0;
    size_t n_selector = 0;
    size_t n_exact = 0;
    size_t n_no_candidates = 0;
    size_t n_copy_offers = 0;
    size_t n_copy_unavailable = 0;
    size_t n_min_rejects = 0;
    size_t n_forbidden = 0;
    size_t n_ghost_skips = 0;

    common_speculative_impl_lsp_index(const common_params_speculative & params, uint32_t n_seq)
        : common_speculative_impl(COMMON_SPECULATIVE_TYPE_LSP, n_seq, std::max(0, params.draft.n_max))
        , params(params.lsp)
    {
        if (n_seq != 1) {
            throw std::runtime_error("lsp index speculative decoding supports a single sequence");
        }

        auto * ctx_tgt = params.draft.ctx_tgt;
        if (ctx_tgt == nullptr) {
            throw std::runtime_error("lsp index speculative decoding requires the target context");
        }
        if (this->params.index_path.empty()) {
            throw std::runtime_error("lsp index speculative decoding requires --spec-lsp-index");
        }

        std::string error;
        if (!index.load(this->params.index_path, error)) {
            throw std::runtime_error(string_format("cannot load --spec-lsp-index %s: %s",
                    this->params.index_path.c_str(), error.c_str()));
        }

        if (!this->params.raw_prompt) {
            throw std::runtime_error("LSP index needs a raw source prompt; use llama-speculative-simple");
        }
        index_min = std::max(1, this->params.index_min);
        if (std::find(params.types.begin(), params.types.end(), COMMON_SPECULATIVE_TYPE_DRAFT_DSPARK) != params.types.end()) {
            initial_yield = 0.5 * n_max;
        }

        if (index.empty() && !this->params.trust_match) {
            SPC_WRN("--spec-lsp-index %s has no names or receivers; the index speculator will always abstain\n",
                    this->params.index_path.c_str());
        }

        vocab   = llama_model_get_vocab(llama_get_model(ctx_tgt));
        n_vocab = llama_vocab_n_tokens(vocab);

        id_bos  = llama_vocab_bos (vocab);
        id_eos  = llama_vocab_eos (vocab);
        id_eot  = llama_vocab_eot (vocab);
        id_sep  = llama_vocab_sep (vocab);
        id_pad  = llama_vocab_pad (vocab);
        id_mask = llama_vocab_mask(vocab);

        SPC_TRC("%s", "adding speculative implementation 'lsp-index'\n");
        SPC_TRC("- index=%s, names=%zu, receivers=%zu, min=%d, copy=%d\n",
                this->params.index_path.c_str(), index.n_names(), index.n_receivers(),
                index_min, (int) this->params.index_copy);
    }

    ~common_speculative_impl_lsp_index() override {
        fprintf(stderr,
                "lsp_index offers=%zu drafts=%zu offered_tokens=%zu accepted_tokens=%zu "
                "triggers_bare=%zu triggers_selector=%zu copy_offers=%zu copy_unavailable=%zu "
                "exact=%zu no_candidates=%zu span_offers=%zu span_accepted=%zu min_rejects=%zu "
                "forbidden=%zu repeated_rejections_skipped=%zu accept_calls=%zu cost_skips=%zu tail_offers=%zu\n",
                n_offers, n_draft_calls, n_offer_tokens, n_accepted_tokens,
                n_bare, n_selector, n_copy_offers, n_copy_unavailable,
                n_exact, n_no_candidates, span_offers, span_accepted, n_min_rejects,
                n_forbidden, n_ghost_skips, n_accept_calls, skipped_cost, tail_offers);
    }

    bool forbidden(llama_token id) const {
        if (id < 0 || id >= n_vocab) {
            return true;
        }
        if (id == id_bos || id == id_eos || id == id_eot ||
            id == id_sep || id == id_pad || id == id_mask) {
            return true;
        }
        if (llama_vocab_is_control(vocab, id) || llama_vocab_is_eog(vocab, id)) {
            return true;
        }
        const auto attr = llama_vocab_get_attr(vocab, id);
        return (attr & (LLAMA_TOKEN_ATTR_CONTROL | LLAMA_TOKEN_ATTR_UNKNOWN |
                        LLAMA_TOKEN_ATTR_UNUSED  | LLAMA_TOKEN_ATTR_USER_DEFINED)) != 0;
    }

    void append_piece(std::string & text, llama_token id) const {
        if (id < 0 || id >= n_vocab) {
            return;
        }

        char buf[128];
        int32_t n = llama_token_to_piece(vocab, id, buf, sizeof(buf), 0, true);
        if (n < 0) {
            std::string tmp;
            tmp.resize(-n);
            n = llama_token_to_piece(vocab, id, tmp.data(), tmp.size(), 0, true);
            if (n > 0) {
                text.append(tmp.data(), n);
            }
        } else if (n > 0) {
            text.append(buf, n);
        }
    }

    void begin(llama_seq_id seq_id, const llama_tokens & prompt) override {
        GGML_ASSERT(seq_id == 0);

        auto & st = state;
        st.text = *params.raw_prompt;
        st.n_tokens = prompt.size() + 1; // begin() receives the prompt without id_last
        st.initial_id_last = true;
        st.valid = true;

        last_trigger = std::string::npos;
        rejected = false;
        last_span = false;
        tail.clear();
        fallback_yield = initial_yield;
        match_rate[0] = 0.5;
        match_rate[1] = 0.75;
        bid_length = 0;
    }

    bool process(const common_batch & /*batch*/) override {
        // the batch may contain uncommitted draft tokens, never feed it to the index
        return true;
    }

    bool commit_state(const common_speculative_draft_params & dp) {
        auto & st = state;
        if (!st.valid) {
            return false;
        }

        const auto & prompt = *dp.prompt;
        if (prompt.size() < st.n_tokens) {
            if (st.initial_id_last && prompt.size() + 1 == st.n_tokens) {
                // begin() got prompt without id_last, which raw_prompt already contains
                st.initial_id_last = false;
                return true;
            }
            st.valid = false;
            st.text.clear();
            st.n_tokens = 0;
            st.initial_id_last = false;
            return false;
        }

        for (size_t i = st.n_tokens; i < prompt.size(); ++i) {
            append_piece(st.text, prompt[i]);
        }
        st.n_tokens = prompt.size();
        st.initial_id_last = false;

        // id_last is committed after the prompt but is not part of it yet
        append_piece(st.text, dp.id_last);
        st.n_tokens++;
        return true;
    }

    bool offer(common_speculative_draft_params & dp, llama_tokens ids, size_t limit, size_t trigger,
               bool copied, bool span) {
        if (ids.size() > limit) {
            ids.resize(limit);
        }
        if ((int) ids.size() < index_min) {
            n_min_rejects++;
            return false;
        }
        for (llama_token id : ids) {
            if (forbidden(id)) {
                n_forbidden++;
                return false;
            }
        }
        if (!params.index_min && match_rate[span] * ids.size() < std::max(0.5, fallback_yield - 0.75)) {
            skipped_cost++;
            return false;
        }
        if (params.index_chunk && ids.size() > (size_t) params.index_chunk) {
            const size_t chunk = params.index_chunk;
            expected_bonus = ids[chunk];
            tail.assign(ids.begin() + chunk + 1, ids.end());
            tail_pos = dp.prompt->size() + chunk + 1;
            ids.resize(chunk);
        }
        n_offers++;
        n_offer_tokens += ids.size();
        n_copy_offers += copied;
        span_offers += span;
        last_span = span;
        bid_length = ids.size();
        last_trigger = trigger;
        rejected = false;
        *dp.result = std::move(ids);
        return true;
    }

    bool offer_span(common_speculative_draft_params & dp, int limit) {
        const auto & history = *dp.prompt;
        const int end = history.size();
        int best = 0, next = -1;
        // Prefer the longest context, then the most recent occurrence.
        for (int i = end - 2; i >= std::max(1, end - 2048); --i) {
            if (history[i] != dp.id_last || history[i - 1] != history[end - 1]) {
                continue;
            }
            int n = 2;
            while (n <= i && n < 16 && history[i - n] == history[end - n]) {
                ++n;
            }
            if (n > best) {
                best = n;
                next = i + 1;
                if (best == 16) {
                    break;
                }
            }
        }
        if (next < 0) {
            return false;
        }
        const int count = std::min(end - next, best < 4 ? std::min(limit, 4) : limit);
        if (count < index_min) {
            return false;
        }
        if (!params.trust_match || best < params.trust_match) {
            std::string witness;
            for (int i = next - best; i < next + count; ++i) {
                append_piece(witness, history[i]);
            }
            if (!index.contains_anchor(witness)) {
                return false;
            }
        }
        return offer(dp, llama_tokens(history.begin() + next, history.begin() + next + count),
                     limit, std::string::npos, false, true);
    }

    void draft(common_speculative_draft_params_vec & dparams) override {
        assert(dparams.size() == n_seq);

        auto & dp = dparams[0];
        n_draft_calls++;

        if (!dp.drafting || dp.result == nullptr || dp.prompt == nullptr) {
            return;
        }

        // runtime draft limit: 0 disables drafting, -1 defers to the implementation limit
        if (dp.n_max == 0) {
            return;
        }
        const int32_t limit = dp.n_max > 0 ? std::min(dp.n_max, n_max) : n_max;
        if (limit <= 0) {
            return;
        }

        if ((index.empty() && !params.trust_match) || !commit_state(dp)) {
            return;
        }

        auto & st = state;
        if (st.text.empty()) {
            return;
        }

        if (!tail.empty()) {
            llama_tokens remaining;
            remaining.swap(tail);
            if (dp.prompt->size() == tail_pos && dp.id_last == expected_bonus &&
                    offer(dp, std::move(remaining), limit, last_trigger, false, last_span)) {
                ++tail_offers;
                return;
            }
        }
        if (params.index_span && offer_span(dp, limit)) {
            return;
        }
        const auto resolved = index.resolve(st.text, params.index_copy);
        if (resolved.type == common_lsp_index::trigger::kind::none || resolved.n_candidates == 0) {
            n_no_candidates++;
            return;
        }
        if (rejected && resolved.begin == last_trigger) {
            n_ghost_skips++;
            return;
        }
        if (resolved.type == common_lsp_index::trigger::kind::bare) {
            n_bare++;
        } else {
            n_selector++;
        }

        const bool selector = resolved.type == common_lsp_index::trigger::kind::selector;

        for (size_t i = 0; i < resolved.n_candidates; ++i) {
            const auto & candidate = *resolved.candidates[i];
            const std::string_view suffix = std::string_view(candidate.name).substr(resolved.partial.size());

            if (params.index_copy) {
                const auto copy = common_lsp_index::symbol_index::find_copy(
                        st.text, candidate.name, resolved.receiver, selector, resolved.begin);
                if (copy.available) {
                    std::string combined;
                    combined.reserve(suffix.size() + copy.length);
                    combined.append(suffix);
                    combined.append(st.text.data() + copy.begin, copy.length);
                    if (offer(dp, common_tokenize(vocab, combined, false, false), limit, resolved.begin, true, false)) {
                        return;
                    }
                } else {
                    n_copy_unavailable++;
                }
            }

            if (suffix.empty()) {
                n_exact++;
                continue;
            }

            if (offer(dp, common_tokenize(vocab, std::string(suffix), false, false), limit, resolved.begin, false, false)) {
                return;
            }
        }
    }

    void accept(llama_seq_id /*seq_id*/, uint16_t n_accepted, bool is_other) override {
        n_accept_calls++;
        if (is_other) {
            if (!params.index_min) {
                fallback_yield += 0.25 * (n_accepted - fallback_yield);
            }
            return; // accepted tokens belong to another implementation's offer
        }

        if (!bid_length) {
            return;
        }
        if (!params.index_min) {
            double & rate = match_rate[last_span];
            rate += 0.25 * (double(n_accepted) / bid_length - rate);
        }
        if (n_accepted != bid_length) {
            tail.clear();
        }
        bid_length = 0;
        n_accepted_tokens += n_accepted;
        if (last_span) {
            span_accepted += n_accepted;
        }
        rejected = n_accepted == 0;
    }
};
