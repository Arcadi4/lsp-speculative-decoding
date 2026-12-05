// draft tokens from a local LSP draft service:
//
// the committed source is kept incrementally from the draft params (committed prompt + id_last)
// and POSTed as text/plain to http://127.0.0.1:<port>/draft. A text/plain response is tokenized
// as a suffix without adding special tokens or parsing special token text. A JSON integer token
// array is accepted as well (PoC), with every id range-checked and special/control ids rejected.
// In async mode a single HTTP request may be in flight while the target decodes; a ready response
// is rebased by the exact bytes committed since its cursor and only the remaining suffix is used.
// Any failure or abstention leaves the draft empty, so the next speculative implementation runs.
struct common_speculative_impl_lsp : public common_speculative_impl {
    common_params_speculative_lsp params;

    const llama_vocab * vocab = nullptr;
    int32_t n_vocab = 0;

    llama_token id_bos  = LLAMA_TOKEN_NULL;
    llama_token id_eos  = LLAMA_TOKEN_NULL;
    llama_token id_eot  = LLAMA_TOKEN_NULL;
    llama_token id_sep  = LLAMA_TOKEN_NULL;
    llama_token id_pad  = LLAMA_TOKEN_NULL;
    llama_token id_mask = LLAMA_TOKEN_NULL;

    std::unique_ptr<httplib::Client> client;

    // committed source of the single supported sequence
    struct seq_state {
        std::string text;    // raw committed bytes, may end in a partial UTF-8 sequence
        size_t n_tokens = 0; // number of committed tokens represented in text
        bool initial_id_last = false; // raw_prompt already contains the first draft's id_last
        bool valid = true;   // false after a rewind, until begin()
        uint64_t epoch = 0;  // invalidates requests across begin/rewind
    } state;

    static constexpr int32_t timeout_ms         = 250;
    static constexpr size_t  max_request_bytes  = 4u*1024u*1024u;
    static constexpr size_t  max_response_bytes = 1u*1024u*1024u;

    struct http_response {
        bool ok = false;
        int32_t status = 0;
        std::string content_type;
        std::string body;
    };

    struct pending_request {
        std::future<http_response> future;
        uint64_t epoch = 0;
        size_t origin = 0; // byte offset of the request cursor in seq_state::text
        int32_t limit = 0;
        bool counted_unconsumed = false;
    };

    std::unique_ptr<pending_request> inflight;

    int64_t retry_after_us = 0;
    bool warned_oversize = false;
    bool warned_unavailable = false;

    // async diagnostics, logged once at teardown
    size_t n_requests = 0;
    size_t n_offered = 0;
    size_t n_offered_same = 0;
    size_t n_offered_rebased = 0;
    size_t n_abstain = 0;
    size_t n_diverged = 0;
    size_t n_exhausted = 0;
    size_t n_busy = 0;
    size_t n_unconsumed = 0;
    size_t n_errors = 0;
    size_t n_retry = 0;
    size_t n_wait_calls = 0;
    size_t n_wait_timeouts = 0;
    int64_t n_wait_us = 0;

    common_speculative_impl_lsp(const common_params_speculative & params, uint32_t n_seq)
        : common_speculative_impl(COMMON_SPECULATIVE_TYPE_LSP, n_seq, std::max(0, params.draft.n_max))
        , params(params.lsp)
    {
        if (n_seq != 1) {
            throw std::runtime_error("lsp speculative decoding supports a single sequence");
        }

        auto * ctx_tgt = params.draft.ctx_tgt;
        if (ctx_tgt == nullptr || params.lsp.raw_prompt == nullptr) {
            throw std::runtime_error(
                    "lsp speculative decoding requires the exact raw committed source of a single "
                    "sequence; the caller must set common_params_speculative_lsp::raw_prompt");
        }

        if (this->params.port < 1 || this->params.port > 65535) {
            throw std::runtime_error(string_format("invalid lsp port: %d", this->params.port));
        }
        if (this->params.wait_ms < 0 || this->params.wait_ms > 250) {
            throw std::runtime_error(string_format("invalid lsp wait: %d ms", this->params.wait_ms));
        }
        if (!this->params.async && this->params.wait_ms != 0) {
            SPC_WRN("%s", "--spec-lsp-wait-ms is ignored without --spec-lsp-async\n");
            this->params.wait_ms = 0;
        }

        vocab   = llama_model_get_vocab(llama_get_model(ctx_tgt));
        n_vocab = llama_vocab_n_tokens(vocab);

        id_bos  = llama_vocab_bos (vocab);
        id_eos  = llama_vocab_eos (vocab);
        id_eot  = llama_vocab_eot (vocab);
        id_sep  = llama_vocab_sep (vocab);
        id_pad  = llama_vocab_pad (vocab);
        id_mask = llama_vocab_mask(vocab);

        client = std::make_unique<httplib::Client>("http://127.0.0.1:" + std::to_string(this->params.port));
        client->set_keep_alive(true);
        client->set_follow_location(false); // never leave loopback
        client->set_connection_timeout(timeout_ms / 1000, (timeout_ms % 1000) * 1000);
        client->set_read_timeout      (timeout_ms / 1000, (timeout_ms % 1000) * 1000);
        client->set_write_timeout     (timeout_ms / 1000, (timeout_ms % 1000) * 1000);

        SPC_TRC("%s", "adding speculative implementation 'lsp'\n");
        SPC_TRC("- port=%d, n_max=%d, async=%d, wait_ms=%d\n",
                this->params.port, n_max, (int) this->params.async, this->params.wait_ms);
    }

    ~common_speculative_impl_lsp() override {
        if (inflight) {
            invalidate_pending();
            if (inflight->future.valid()) {
                inflight->future.wait();
            }
            inflight.reset();
        }

        if (this->params.async) {
            fprintf(stderr,
                    "lsp_async requests=%zu offered=%zu offered_same=%zu offered_rebased=%zu "
                    "abstain=%zu diverged=%zu exhausted=%zu busy=%zu unconsumed=%zu "
                    "errors=%zu retry=%zu wait_ms=%d wait_calls=%zu wait_timeouts=%zu "
                    "wait_us=%" PRId64 "\n",
                    n_requests, n_offered, n_offered_same, n_offered_rebased,
                    n_abstain, n_diverged, n_exhausted, n_busy, n_unconsumed,
                    n_errors, n_retry, this->params.wait_ms,
                    n_wait_calls, n_wait_timeouts, n_wait_us);
        }
    }

    void invalidate_pending() {
        if (inflight && !inflight->counted_unconsumed) {
            inflight->counted_unconsumed = true;
            n_unconsumed++;
        }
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

    static bool valid_utf8(std::string_view s) {
        for (size_t off = 0; off < s.size(); ) {
            const auto r = common_parse_utf8_codepoint(s, off);
            if (r.status != utf8_parse_result::SUCCESS) {
                return false;
            }
            off += r.bytes_consumed;
        }
        return true;
    }

    // cheap trigger gate: only ask for a suffix after an identifier-like byte
    static bool trigger_byte(unsigned char c) {
        return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
               (c >= '0' && c <= '9') || c == '_' || c == '.' || c >= 0x80;
    }

    void append_piece(seq_state & st, llama_token id) {
        if (id < 0 || id >= n_vocab) {
            return;
        }

        char buf[128];
        int32_t n = llama_token_to_piece(vocab, id, buf, sizeof(buf), 0, true);
        if (n < 0) {
            std::string tmp;
            tmp.resize(-n);
            n = llama_token_to_piece(vocab, id, &tmp[0], tmp.size(), 0, true);
            if (n > 0) {
                st.text.append(tmp.data(), n);
            }
        } else if (n > 0) {
            st.text.append(buf, n);
        }
    }

    void append_tokens(seq_state & st, const llama_tokens & tokens, size_t begin, size_t end) {
        for (size_t i = begin; i < end && i < tokens.size(); ++i) {
            append_piece(st, tokens[i]);
        }
    }

    void begin(llama_seq_id seq_id, const llama_tokens & prompt) override {
        GGML_ASSERT(seq_id == 0);

        auto & st = state;
        st.epoch++;
        invalidate_pending();

        st.text = *params.raw_prompt; // exact source: no BOS or tokenizer normalization
        st.n_tokens = prompt.size() + 1; // begin() receives prompt without id_last
        st.initial_id_last = true;
        st.valid = true;
    }

    bool process(const common_batch & /*batch*/) override {
        // the batch may contain uncommitted draft tokens, never feed it to the service
        return true;
    }

    bool parse_json_ids(const std::string & body, int32_t limit, llama_tokens & ids) const {
        try {
            const common_json json = common_json::parse(body);
            if (!json.is_array()) {
                return false;
            }

            const size_t n = std::min<size_t>(json.size(), (size_t) limit);
            ids.reserve(n);
            for (size_t i = 0; i < n; ++i) {
                const common_json & el = json.at(i);
                if (!el.is_number_integer()) {
                    ids.clear();
                    return false;
                }
                const auto value = el.get<long long>();
                if (value < 0 || value >= n_vocab) {
                    ids.clear();
                    return false;
                }
                const llama_token id = (llama_token) value;
                if (forbidden(id)) {
                    ids.clear();
                    return false;
                }
                ids.push_back(id);
            }
        } catch (const std::exception &) {
            ids.clear();
            return false;
        }
        return true;
    }

    bool parse_text_ids(const std::string & body, int32_t limit, llama_tokens & ids) const {
        if (body.empty() || !valid_utf8(body)) {
            return false;
        }

        try {
            ids = common_tokenize(vocab, body, false, false);
        } catch (const std::exception &) {
            ids.clear();
            return false;
        }

        for (const llama_token id : ids) {
            if (forbidden(id)) {
                ids.clear();
                return false;
            }
        }

        if (ids.size() > (size_t) limit) {
            ids.resize(limit);
        }

        return !ids.empty();
    }

    bool parse_response(const std::string & body, const std::string & ctype, int32_t limit, llama_tokens & result) {
        if (ctype.rfind("application/json", 0) == 0) {
            if (!parse_json_ids(body, limit, result)) {
                result.clear();
                return false;
            }
        } else if (ctype.rfind("text/plain", 0) == 0) {
            if (!parse_text_ids(body, limit, result)) {
                result.clear();
                return false;
            }
        } else {
            return false;
        }

        return !result.empty();
    }

    // Advance the committed source by the exact token delta since the previous call. The prompt is
    // append-only while a generation is live; a shorter prefix is a rewind, which fails closed
    // until the next begin() because there is no exact committed byte source to rebase against.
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
            st.epoch++;
            invalidate_pending();
            st.text.clear();
            st.n_tokens = 0;
            st.initial_id_last = false;
            return false;
        }

        append_tokens(st, prompt, st.n_tokens, prompt.size());
        st.n_tokens = prompt.size();
        st.initial_id_last = false;

        // id_last is committed after the prompt but is not part of it yet
        append_piece(st, dp.id_last);
        st.n_tokens++;
        return true;
    }

    static http_response http_post(httplib::Client * client, const std::string & text) {
        http_response out;
        out.body.reserve(256);
        bool too_large = false;

        try {
            const httplib::Headers headers = {
                {"Accept", "text/plain, application/json"},
            };

            auto res = client->Post("/draft", headers, text, "text/plain; charset=utf-8",
                [&](const char * data, size_t data_length) {
                    if (out.body.size() + data_length > max_response_bytes) {
                        too_large = true;
                        return false;
                    }
                    out.body.append(data, data_length);
                    return true;
                });

            if (!res || too_large) {
                return out;
            }

            out.ok = true;
            out.status = res->status;
            out.content_type = res->get_header_value("Content-Type");
        } catch (const std::exception &) {
            out.ok = false;
        }

        return out;
    }

    void launch_request(int32_t limit) {
        auto & st = state;

        auto request = std::make_unique<pending_request>();
        request->epoch = st.epoch;
        request->origin = st.text.size();
        request->limit = limit;

        std::string text = st.text;
        try {
            request->future = std::async(std::launch::async,
                [client_ptr = client.get(), text = std::move(text)]() {
                    return http_post(client_ptr, text);
                });
        } catch (const std::exception &) {
            n_errors++;
            retry_after_us = ggml_time_us() + 1000*1000;
            return;
        }

        inflight = std::move(request);
        n_requests++;
    }

    bool consume_response(
            const pending_request & request,
            const http_response & response,
            int32_t limit,
            llama_tokens & result) {
        if (!response.ok) {
            n_errors++;
            retry_after_us = ggml_time_us() + 1000*1000;
            if (!warned_unavailable) {
                SPC_WRN("lsp draft service on 127.0.0.1:%d is unavailable, falling back\n", params.port);
                warned_unavailable = true;
            }
            return false;
        }

        retry_after_us = 0;
        warned_unavailable = false;

        if (response.status == 204) {
            n_abstain++;
            return false; // explicit abstention, fall through to the next implementation
        }
        if (response.status != 200) {
            n_errors++;
            return false;
        }

        const auto offer = [&](llama_tokens && ids, bool rebased) {
            result = std::move(ids);
            n_offered++;
            if (rebased) {
                n_offered_rebased++;
            } else {
                n_offered_same++;
            }
        };

        if (response.content_type.rfind("application/json", 0) == 0) {
            if (request.origin != state.text.size()) {
                // token ids are only safe when the byte cursor has not advanced; the synchronous
                // id path is still available through parse_response()
                n_abstain++;
                return false;
            }

            llama_tokens ids;
            if (!parse_json_ids(response.body, limit, ids)) {
                n_errors++;
                return false;
            }
            if (ids.empty()) {
                n_abstain++;
                return false;
            }

            offer(std::move(ids), false);
            return true;
        }

        if (response.content_type.rfind("text/plain", 0) != 0) {
            n_errors++;
            return false;
        }

        if (response.body.empty()) {
            n_abstain++;
            return false;
        }
        if (!valid_utf8(response.body)) {
            n_errors++;
            return false;
        }
        if (request.origin > state.text.size()) {
            n_diverged++;
            return false;
        }

        const std::string_view committed(state.text.data() + request.origin,
                                         state.text.size() - request.origin);
        const std::string_view body(response.body);

        if (committed.size() >= body.size()) {
            if (std::memcmp(body.data(), committed.data(), body.size()) != 0) {
                n_diverged++;
                return false;
            }
            n_exhausted++; // the committed bytes already consumed the whole prediction
            return false;
        }
        if (committed.size() > 0 &&
                std::memcmp(committed.data(), body.data(), committed.size()) != 0) {
            n_diverged++;
            return false;
        }

        const std::string_view suffix = body.substr(committed.size());
        if (!committed.empty() && !valid_utf8(suffix)) {
            // the committed bytes stopped inside a UTF-8 sequence; tokenizing the remainder would
            // silently change the cursor
            n_abstain++;
            return false;
        }

        llama_tokens ids;
        try {
            ids = common_tokenize(vocab, std::string(suffix), false, false);
        } catch (const std::exception &) {
            n_errors++;
            return false;
        }
        for (const llama_token id : ids) {
            if (forbidden(id)) {
                n_errors++;
                return false;
            }
        }
        if (ids.size() > (size_t) limit) {
            ids.resize(limit);
        }
        if (ids.empty()) {
            n_abstain++;
            return false;
        }

        offer(std::move(ids), !committed.empty());
        return true;
    }

    bool harvest_ready(int32_t limit, llama_tokens & result) {
        if (!inflight || !inflight->future.valid() ||
                inflight->future.wait_for(std::chrono::milliseconds(0)) != std::future_status::ready) {
            return false;
        }

        pending_request request = std::move(*inflight);
        inflight.reset();

        if (request.epoch != state.epoch) {
            if (!request.counted_unconsumed) {
                n_unconsumed++;
            }
            return false;
        }

        http_response response;
        try {
            response = request.future.get();
        } catch (const std::exception &) {
            n_errors++;
            return false;
        }

        const int32_t use_limit = request.limit > 0 ? std::min(request.limit, limit) : limit;
        return consume_response(request, response, use_limit, result);
    }

    void wait_and_harvest(int32_t limit, llama_tokens & result) {
        if (!inflight || !inflight->future.valid()) {
            return;
        }

        const int64_t t_start = ggml_time_us();
        const bool ready =
            inflight->future.wait_for(std::chrono::milliseconds(params.wait_ms)) == std::future_status::ready;
        n_wait_us += ggml_time_us() - t_start;
        n_wait_calls++;
        if (!ready) {
            n_wait_timeouts++;
            return;
        }

        harvest_ready(limit, result);
    }

    void draft_sync(common_speculative_draft_params & dp, int32_t limit) {
        auto & st = state;

        if (st.text.empty()) {
            return;
        }
        if (st.text.size() > max_request_bytes) {
            if (!warned_oversize) {
                SPC_WRN("lsp request body exceeds %zu bytes, not querying the service\n", max_request_bytes);
                warned_oversize = true;
            }
            return;
        }

        // never send a truncated or malformed committed source
        if (!valid_utf8(st.text)) {
            return;
        }

        // cheap trigger gate: only ask after an identifier-like byte
        if (!trigger_byte((unsigned char) st.text.back())) {
            return;
        }

        if (ggml_time_us() < retry_after_us) {
            return;
        }

        const http_response response = http_post(client.get(), st.text);

        if (!response.ok) {
            retry_after_us = ggml_time_us() + 1000*1000;
            if (!warned_unavailable) {
                SPC_WRN("lsp draft service on 127.0.0.1:%d is unavailable, falling back\n", params.port);
                warned_unavailable = true;
            }
            return;
        }

        retry_after_us = 0;
        warned_unavailable = false;

        if (response.status == 204) {
            return; // explicit abstention, fall through to the next implementation
        }
        if (response.status != 200) {
            return;
        }

        llama_tokens result;
        if (parse_response(response.body, response.content_type, limit, result)) {
            *dp.result = std::move(result);
        }
    }

    void draft_async(common_speculative_draft_params & dp, int32_t limit) {
        auto & st = state;

        // rebase and consume an already completed request before considering a new one
        if (harvest_ready(limit, *dp.result)) {
            return;
        }

        if (st.text.empty()) {
            return;
        }
        if (st.text.size() > max_request_bytes) {
            if (!warned_oversize) {
                SPC_WRN("lsp request body exceeds %zu bytes, not querying the service\n", max_request_bytes);
                warned_oversize = true;
            }
            return;
        }

        if (!valid_utf8(st.text)) {
            return;
        }

        if (!trigger_byte((unsigned char) st.text.back())) {
            return;
        }

        // never queue a second request while the previous response is still on the wire
        if (inflight) {
            n_busy++;
            return;
        }

        if (ggml_time_us() < retry_after_us) {
            n_retry++;
            return;
        }

        launch_request(limit);

        if (inflight && params.wait_ms > 0) {
            wait_and_harvest(limit, *dp.result);
        }
    }

    void draft(common_speculative_draft_params_vec & dparams) override {
        assert(dparams.size() == n_seq);

        auto & dp = dparams[0];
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

        if (!commit_state(dp)) {
            return;
        }

        if (params.async) {
            draft_async(dp, limit);
        } else {
            draft_sync(dp, limit);
        }
    }

    void accept(llama_seq_id /*seq_id*/, uint16_t /*n_accepted*/, bool /*is_other*/) override {
        // noop: the committed state is derived from the draft params
    }
};
