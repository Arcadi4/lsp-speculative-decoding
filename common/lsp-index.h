#pragma once

// Local Go symbol index consumed by --spec-type lsp --spec-lsp-index FILE.
//
// The producer (lsp-draft -index) emits one JSON object:
//
//   {"receivers":{"entry":["AccountIdentifier", ...]},"names":["PackageName", ...]}
//
// Candidate order in each array is the producer's rank. The loader sorts a copy by
// name for prefix lookup and remembers that rank as a tie breaker. Nothing in this
// header tokenizes text or talks to a model: the speculator resolves a trailing
// identifier against the committed source, ranks ambiguous candidates by recent
// committed usage, and hands tokens to the ordinary verifier.

#include "json.h"

#include <algorithm>
#include <cstdint>
#include <fstream>
#include <iterator>
#include <string>
#include <string_view>
#include <vector>

namespace common_lsp_index {

inline bool is_ident_byte(unsigned char c) {
    return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
           (c >= '0' && c <= '9') || c == '_' || c >= 0x80;
}

struct entry {
    std::string name;
    uint32_t    rank = 0; // producer order, lower is better
};

struct trigger {
    enum class kind {
        none,
        bare,     // a trailing identifier prefix, e.g. "Acc"
        selector, // receiver already typed, e.g. "entry." or "entry.Acc"
    };

    kind type = kind::none;

    size_t          begin = 0; // byte offset in the source where the partial starts
    std::string_view partial;
    std::string_view receiver; // selector only
};

class symbol_index {
public:
    // enough candidates for any realistic prefix ambiguity, and a fixed bound so a
    // miss never allocates
    static constexpr size_t n_candidates_max = 8;

    struct resolved {
        trigger::kind type = trigger::kind::none;

        size_t          begin = 0;
        std::string_view partial;
        std::string_view receiver;

        const entry * candidates[n_candidates_max] = {};
        size_t        n_candidates = 0;
    };

    struct occurrence {
        bool found = false;
        bool preceded_by_dot = false;
        size_t position = 0; // start of the identifier
        size_t name_end = 0;
        std::string_view receiver; // identifier before the dot, selector occurrences only
    };

    struct copy_plan {
        bool   available = false;
        size_t begin = 0;  // offset in the committed source of the first copied byte
        size_t length = 0; // bounded to the same line and to bytes before the trigger
        bool   same_receiver = false;
        bool   leading_space = false; // a whitespace copy, only usable with same_receiver
    };

    bool load(const std::string & path, std::string & error) {
        names_.clear();
        receivers_.clear();

        std::ifstream file(path, std::ios::binary);
        if (!file) {
            error = "cannot open file";
            return false;
        }

        std::string text((std::istreambuf_iterator<char>(file)), std::istreambuf_iterator<char>());
        if (!file.good() && !file.eof()) {
            error = "cannot read file";
            return false;
        }

        const common_json root = common_json::parse_no_throw(text);
        if (root.is_discarded() || !root.is_object()) {
            error = "not a JSON object";
            return false;
        }

        if (root.contains("names") && !root.at("names").is_null()) {
            const common_json & names = root.at("names");
            if (!names.is_array()) {
                error = "\"names\" is not an array";
                return false;
            }
            names_.reserve(names.size());
            for (size_t i = 0; i < names.size(); ++i) {
                const common_json & item = names.at(i);
                if (item.is_string()) {
                    names_.push_back({item.get<std::string>(), (uint32_t) i});
                }
            }
            normalize(names_);
        }

        if (root.contains("receivers") && !root.at("receivers").is_null()) {
            const common_json & receivers = root.at("receivers");
            if (!receivers.is_object()) {
                error = "\"receivers\" is not an object";
                return false;
            }
            receivers_.reserve(receivers.size());
            for (const auto & [name, members] : receivers.items()) {
                if (!members.is_array()) {
                    continue;
                }
                std::vector<entry> list;
                list.reserve(members.size());
                for (size_t i = 0; i < members.size(); ++i) {
                    const common_json & item = members.at(i);
                    if (item.is_string()) {
                        list.push_back({item.get<std::string>(), (uint32_t) i});
                    }
                }
                normalize(list);
                if (!list.empty()) {
                    receivers_.push_back({name, std::move(list)});
                }
            }
            std::sort(receivers_.begin(), receivers_.end(),
                      [](const receiver_set & a, const receiver_set & b) { return a.name < b.name; });
        }

        // A valid but empty index is not an error: it simply always abstains.
        return true;
    }

    bool empty() const {
        return names_.empty() && receivers_.empty();
    }

    size_t n_names() const {
        return names_.size();
    }

    size_t n_receivers() const {
        return receivers_.size();
    }

    // Cheap, allocation free: walks back over at most one identifier and one receiver.
    static trigger parse_trigger(std::string_view text) {
        trigger tr;

        const size_t end = text.size();
        if (end == 0) {
            return tr;
        }

        size_t ident_begin = end;
        while (ident_begin > 0 && is_ident_byte((unsigned char) text[ident_begin - 1])) {
            --ident_begin;
        }

        if (ident_begin > 0 && text[ident_begin - 1] == '.') {
            const size_t recv_end = ident_begin - 1;
            size_t recv_begin = recv_end;
            while (recv_begin > 0 && is_ident_byte((unsigned char) text[recv_begin - 1])) {
                --recv_begin;
            }
            if (recv_end == recv_begin) {
                return tr; // ".." or a leading dot: no receiver to look up
            }
            tr.type = trigger::kind::selector;
            tr.begin = ident_begin;
            tr.partial = text.substr(ident_begin);
            tr.receiver = text.substr(recv_begin, recv_end - recv_begin);
            return tr;
        }

        if (ident_begin < end) {
            tr.type = trigger::kind::bare;
            tr.begin = ident_begin;
            tr.partial = text.substr(ident_begin);
        }

        return tr;
    }

    // Rank candidates sharing the trailing prefix. Usage is counted only in a bounded
    // tail of the committed source. allow_exact=false drops a candidate that is
    // already fully typed, because it has no suffix left to offer.
    resolved resolve(std::string_view text, bool allow_exact) const {
        resolved out;
        const trigger tr = parse_trigger(text);

        out.type = tr.type;
        out.begin = tr.begin;
        out.partial = tr.partial;
        out.receiver = tr.receiver;

        if (tr.type == trigger::kind::none) {
            return out;
        }

        const std::vector<entry> * candidates = nullptr;
        if (tr.type == trigger::kind::selector) {
            const receiver_set * receiver = find_receiver(tr.receiver);
            if (receiver == nullptr) {
                return out;
            }
            candidates = &receiver->members;
        } else {
            candidates = &names_;
        }

        const size_t lo = lower_bound_prefix(*candidates, tr.partial);
        if (lo >= candidates->size() || !starts_with((*candidates)[lo].name, tr.partial)) {
            return out;
        }

        size_t hi = lo;
        while (hi < candidates->size() && starts_with((*candidates)[hi].name, tr.partial)) {
            ++hi;
        }

        const bool selector = tr.type == trigger::kind::selector;
        const size_t window_begin = tr.begin > usage_window ? tr.begin - usage_window : 0;
        const std::string_view window = text.substr(window_begin, tr.begin - window_begin);

        // Ranking a large ambiguous group by scanning the tail once per candidate would
        // be the one hot cost here. Fall back to the producer's rank for wide groups.
        const bool rank_by_usage = hi - lo <= usage_candidates_max;

        ranked top[n_candidates_max];
        size_t n_top = 0;

        for (size_t i = lo; i < hi; ++i) {
            const entry & candidate = (*candidates)[i];
            if (!allow_exact && candidate.name.size() == tr.partial.size()) {
                continue;
            }

            ranked item = { &candidate, 0, 0 };
            if (rank_by_usage) {
                item.score = usage_score(window, candidate.name, tr.receiver, selector, item.recency);
            }
            insert_ranked(top, n_top, item);
        }

        for (size_t i = 0; i < n_top; ++i) {
            out.candidates[i] = top[i].candidate;
        }
        out.n_candidates = n_top;
        return out;
    }

    // Latest whole-identifier occurrence of name that ends at or before `before`.
    static occurrence find_prior(std::string_view text, std::string_view name, size_t before) {
        occurrence out;
        if (name.empty() || before == 0 || name.size() > before) {
            return out;
        }

        size_t search = std::min(before, text.size());
        while (search > 0) {
            const size_t pos = text.rfind(name, search - 1);
            if (pos == std::string_view::npos) {
                break;
            }
            const size_t end = pos + name.size();

            if (end <= before &&
                    (pos == 0 || !is_ident_byte((unsigned char) text[pos - 1])) &&
                    (end == text.size() || !is_ident_byte((unsigned char) text[end]))) {
                out.found = true;
                out.position = pos;
                out.name_end = end;
                if (pos > 0 && text[pos - 1] == '.') {
                    out.preceded_by_dot = true;
                    const size_t recv_end = pos - 1;
                    size_t recv_begin = recv_end;
                    while (recv_begin > 0 && is_ident_byte((unsigned char) text[recv_begin - 1])) {
                        --recv_begin;
                    }
                    out.receiver = text.substr(recv_begin, recv_end - recv_begin);
                }
                return out;
            }

            if (pos == 0) {
                break;
            }
            search = pos;
        }

        return out;
    }

    // The continuation after a prior committed occurrence of `name`, bounded to the
    // same line and to bytes already committed before the current trigger.
    static copy_plan find_copy(
            std::string_view text,
            std::string_view name,
            std::string_view trigger_receiver,
            bool selector,
            size_t before) {
        copy_plan plan;

        size_t search_before = std::min(before, text.size());
        for (int attempt = 0; attempt < max_copy_occurrences && search_before > 0; ++attempt) {
            const occurrence occ = find_prior(text, name, search_before);
            if (!occ.found) {
                break;
            }
            search_before = occ.position; // find an earlier occurrence on the next try

            if (selector) {
                if (!occ.preceded_by_dot) {
                    continue; // a comment or declaration, not a member use
                }
                if (occ.receiver.empty()) {
                    continue;
                }
            }
            if (occ.name_end >= before) {
                continue;
            }

            size_t end = std::min(before, occ.name_end + max_copy_bytes);
            for (size_t i = occ.name_end; i < end; ++i) {
                if (text[i] == '\n' || text[i] == '\r') {
                    end = i;
                    break;
                }
            }
            while (end > occ.name_end && (text[end - 1] == ' ' || text[end - 1] == '\t')) {
                --end;
            }
            if (end == occ.name_end) {
                continue;
            }

            const bool leading_space = text[occ.name_end] == ' ' || text[occ.name_end] == '\t';
            const bool same_receiver = selector && occ.preceded_by_dot &&
                    occ.receiver == trigger_receiver;

            // Copying whitespace is only justified for the same member family on the
            // receiver that is being typed, e.g. "right.AccountIdentifier" -> " {".
            if (leading_space && !same_receiver) {
                continue;
            }

            plan.available = true;
            plan.begin = occ.name_end;
            plan.length = end - occ.name_end;
            plan.same_receiver = same_receiver;
            plan.leading_space = leading_space;
            return plan;
        }

        return plan;
    }

    bool contains_anchor(std::string_view text) const {
        for (size_t i = 0; i < text.size();) {
            if (!is_ident_byte(text[i])) {
                ++i;
                continue;
            }
            const size_t start = i++;
            while (i < text.size() && is_ident_byte(text[i])) {
                ++i;
            }
            const auto word = text.substr(start, i - start);
            if (i < text.size() && text[i] == '.' && find_receiver(word)) {
                return true;
            }
            const size_t p = lower_bound_prefix(names_, word);
            if (p < names_.size() && names_[p].name == word) {
                return true;
            }
        }
        return false;
    }

private:
    struct receiver_set {
        std::string       name;
        std::vector<entry> members;
    };

    struct ranked {
        const entry * candidate = nullptr;
        uint64_t      score = 0;    // recent committed usage
        size_t        recency = 0;  // byte offset of the last counted use
    };

    static constexpr size_t usage_window = 16 * 1024;
    static constexpr size_t usage_candidates_max = 32;
    static constexpr size_t max_copy_bytes = 64;
    static constexpr int    max_copy_occurrences = 16;

    std::vector<entry>        names_;
    std::vector<receiver_set> receivers_;

    static bool starts_with(std::string_view value, std::string_view prefix) {
        return value.size() >= prefix.size() && value.compare(0, prefix.size(), prefix) == 0;
    }

    static void normalize(std::vector<entry> & list) {
        std::sort(list.begin(), list.end(), [](const entry & a, const entry & b) {
            if (a.name != b.name) {
                return a.name < b.name;
            }
            return a.rank < b.rank;
        });
        list.erase(std::unique(list.begin(), list.end(),
                    [](const entry & a, const entry & b) { return a.name == b.name; }), list.end());
    }

    static size_t lower_bound_prefix(const std::vector<entry> & list, std::string_view prefix) {
        size_t lo = 0;
        size_t hi = list.size();
        while (lo < hi) {
            const size_t mid = lo + (hi - lo) / 2;
            if (list[mid].name.compare(0, prefix.size(), prefix) < 0) {
                lo = mid + 1;
            } else {
                hi = mid;
            }
        }
        return lo;
    }

    const receiver_set * find_receiver(std::string_view name) const {
        size_t lo = 0;
        size_t hi = receivers_.size();
        while (lo < hi) {
            const size_t mid = lo + (hi - lo) / 2;
            const std::string_view key = receivers_[mid].name;
            if (key < name) {
                lo = mid + 1;
            } else if (key > name) {
                hi = mid;
            } else {
                return &receivers_[mid];
            }
        }
        return nullptr;
    }

    // bytes of window where the whole name occurs, excluding longer identifiers
    static uint64_t usage_score(
            std::string_view window,
            std::string_view name,
            std::string_view receiver,
            bool selector,
            size_t & recency) {
        if (window.empty() || name.empty() || name.size() > window.size()) {
            return 0;
        }

        uint64_t score = 0;
        size_t from = 0;
        while (from + name.size() <= window.size()) {
            const size_t pos = window.find(name, from);
            if (pos == std::string_view::npos) {
                break;
            }
            const size_t end = pos + name.size();
            const bool whole =
                (pos == 0 || !is_ident_byte((unsigned char) window[pos - 1])) &&
                (end == window.size() || !is_ident_byte((unsigned char) window[end]));
            if (whole) {
                uint64_t weight = 1;
                if (pos > 0 && window[pos - 1] == '.') {
                    weight += 2; // member use of this family on any receiver
                    if (selector && !receiver.empty()) {
                        const size_t recv_end = pos - 1;
                        size_t recv_begin = recv_end;
                        while (recv_begin > 0 && is_ident_byte((unsigned char) window[recv_begin - 1])) {
                            --recv_begin;
                        }
                        if (recv_end - recv_begin == receiver.size() &&
                                window.substr(recv_begin, receiver.size()) == receiver &&
                                (recv_begin == 0 || !is_ident_byte((unsigned char) window[recv_begin - 1]))) {
                            weight += 4; // same receiver, strongest evidence
                        }
                    }
                }
                score += weight;
                if (end > recency) {
                    recency = end;
                }
            }
            from = pos + 1;
        }
        return score;
    }

    static void insert_ranked(ranked (&top)[n_candidates_max], size_t & size, const ranked & item) {
        size_t at = size;
        while (at > 0 && better(item, top[at - 1])) {
            --at;
        }
        if (at >= n_candidates_max) {
            return;
        }
        const size_t last = std::min(size, n_candidates_max - 1);
        for (size_t i = last; i > at; --i) {
            top[i] = top[i - 1];
        }
        top[at] = item;
        if (size < n_candidates_max) {
            ++size;
        }
    }

    static bool better(const ranked & a, const ranked & b) {
        if (a.score != b.score) {
            return a.score > b.score;
        }
        if (a.recency != b.recency) {
            return a.recency > b.recency;
        }
        if (a.candidate->rank != b.candidate->rank) {
            return a.candidate->rank < b.candidate->rank;
        }
        return a.candidate->name < b.candidate->name;
    }
};

} // namespace common_lsp_index
