#include "lsp-index.h"

#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <string>

using common_lsp_index::symbol_index;
using common_lsp_index::trigger;

static void check(bool ok, const char * what) {
    if (!ok) {
        std::fprintf(stderr, "FAIL: %s\n", what);
        std::exit(1);
    }
}

static void write_file(const std::string & path, const char * text) {
    std::ofstream file(path, std::ios::binary);
    file << text;
}

int main() {
    const std::string path = "test-lsp-index.json";

    write_file(path,
            R"({"receivers":{"entry":["AccountIdentifier","Account","Entry"]},)"
            R"("names":["AccountIdentifier","Account","Entry","PackageName"]})");

    symbol_index index;
    std::string error;
    check(index.load(path, error), "load index");
    check(index.n_names() == 4, "name count");
    check(index.n_receivers() == 1, "receiver count");
    check(index.contains_anchor("return entry.Acc"), "indexed receiver in a span");
    check(index.contains_anchor("(*PackageName)"), "indexed package symbol in a span");
    check(!index.contains_anchor("return reentry.Acc + PackageNames"), "identifier substring is not an anchor");

    {
        const trigger tr = symbol_index::parse_trigger("return entry.");
        check(tr.type == trigger::kind::selector, "selector trigger");
        check(tr.partial.empty(), "empty selector partial");
        check(tr.receiver == "entry", "selector receiver");
    }
    {
        const trigger tr = symbol_index::parse_trigger("entry.Acc");
        check(tr.type == trigger::kind::selector, "partial selector trigger");
        check(tr.partial == "Acc", "selector partial");
        check(tr.receiver == "entry", "partial selector receiver");
    }
    {
        const trigger tr = symbol_index::parse_trigger("x := Acc");
        check(tr.type == trigger::kind::bare, "bare trigger");
        check(tr.partial == "Acc", "bare partial");
    }
    {
        const trigger tr = symbol_index::parse_trigger("return 1;");
        check(tr.type == trigger::kind::none, "no trigger after punctuation");
    }
    {
        const trigger tr = symbol_index::parse_trigger("");
        check(tr.type == trigger::kind::none, "no trigger on empty source");
    }

    {
        const auto r = index.resolve("entry.Acc", false);
        check(r.n_candidates == 2, "ambiguous prefix");
        check(r.candidates[0]->name == "AccountIdentifier", "producer rank breaks a cold tie");
    }
    {
        const auto r = index.resolve("foo.entry.Acc", false);
        check(r.n_candidates == 2, "selector uses the last receiver");
        check(r.candidates[0]->name == "AccountIdentifier", "producer rank for a qualified selector");
    }
    {
        const auto r = index.resolve("entry.Account. entry.Account. entry.Acc", false);
        check(r.n_candidates == 2, "usage ranking candidate count");
        check(r.candidates[0]->name == "Account", "same receiver usage outranks producer order");
    }
    {
        const auto r = index.resolve("entry.AccountIdentifier", false);
        check(r.n_candidates == 0, "exact match has no suffix");
    }
    {
        const auto r = index.resolve("entry.AccountIdentifier", true);
        check(r.n_candidates == 1, "copy mode keeps the exact match");
        check(r.candidates[0]->name == "AccountIdentifier", "exact match name");
    }
    {
        const auto r = index.resolve("foo.Acc", false);
        check(r.n_candidates == 0, "unknown receiver abstains");
    }
    {
        const auto r = index.resolve("zzz", false);
        check(r.n_candidates == 0, "unknown prefix abstains");
    }

    {
        const std::string text =
            "if left.AccountIdentifier != right.AccountIdentifier {\n"
            "\treturn right.Acc";
        const size_t trigger_begin = text.size() - 3;
        const auto plan = symbol_index::find_copy(text, "AccountIdentifier", "right", true, trigger_begin);
        check(plan.available, "copy available on the same receiver");
        check(plan.same_receiver, "copy records the same receiver");
        check(plan.leading_space, "copy sees the leading space");
        check(std::string(text.substr(plan.begin, plan.length)) == " {", "copy takes one bounded line");
    }
    {
        const std::string text = "if left.AccountIdentifier != right.Acc";
        const size_t trigger_begin = text.size() - 3;
        const auto plan = symbol_index::find_copy(text, "AccountIdentifier", "right", true, trigger_begin);
        check(!plan.available, "whitespace copy from another receiver is weak");
    }
    {
        const std::string text = "right.AccountIdentifier\nright.Acc";
        const size_t trigger_begin = text.size() - 3;
        const auto plan = symbol_index::find_copy(text, "AccountIdentifier", "right", true, trigger_begin);
        check(!plan.available, "newline continuation is not copied");
    }

    // null values and duplicate names are skipped, not fatal
    write_file(path, R"({"receivers":{"entry":null,"bad":[1,"Account","Account"]},)"
                     R"("names":["Account",null,"Account"]})");
    symbol_index partial;
    error.clear();
    check(partial.load(path, error), "load index with null entries");
    check(partial.n_names() == 1, "null names skipped");
    check(partial.n_receivers() == 1, "null receivers skipped");
    {
        const auto r = partial.resolve("bad.Acc", false);
        check(r.n_candidates == 1 && r.candidates[0]->name == "Account", "duplicate names deduped");
    }

    write_file(path, R"({"receivers":null,"names":null})");
    symbol_index null_sections;
    error.clear();
    check(null_sections.load(path, error), "null sections load as empty");
    check(null_sections.empty(), "null sections are empty");

    write_file(path, R"({"receivers":{},"names":[]})");
    symbol_index empty;
    error.clear();
    check(empty.load(path, error), "empty index loads");
    check(empty.empty(), "empty index is empty");
    check(empty.resolve("entry.Acc", false).n_candidates == 0, "empty index abstains");

    write_file(path, "{not json");
    symbol_index bad;
    error.clear();
    check(!bad.load(path, error), "malformed index fails to load");
    check(!error.empty(), "malformed index reports an error");

    std::remove(path.c_str());
    std::puts("ok");
    return 0;
}
