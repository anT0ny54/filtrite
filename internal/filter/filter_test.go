package filter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
)

func readRules(t *testing.T, in, rej string) ([]string, Stats) {
	t.Helper()
	var rules []string
	st, err := ReadFileToSinkContext(context.Background(), in, rej, func(rule string) error {
		rules = append(rules, rule)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return rules, st
}

// optimizeRules exercises the same production transformation used by the
// builder: the third-party guard applied by ExternalSorter.Add, followed by
// deduplication, canonical sorting, and merge.
func optimizeRules(t *testing.T, rules []string) ([]string, int) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "out.txt")
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), DefaultSortChunkBytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range rules {
		if err := sorter.Add(rule); err != nil {
			t.Fatal(err)
		}
	}
	result, err := sorter.FinishContext(context.Background(), out)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"), result.Duplicates
}

func TestHostsEntryRequiresExactlyOneSpace(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rejected.txt")
	input := "0.0.0.0 ads.example\n0.0.0.0  ads.example\n0.0.0.0\tads.example\n0.0.0.0 ads.example extra\n"
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	if len(rules) != 1 || rules[0] != "||ads.example^" {
		t.Fatalf("rules=%v, want one normalized hosts rule", rules)
	}
	if st.Rejected != 3 {
		t.Fatalf("rejected=%d, want 3", st.Rejected)
	}
}

func TestBuilderAndOptimizer(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	input := strings.Join([]string{
		"! c",
		"||Example.COM^",
		"||example.com/path/*",
		"@@||example.com/ok.js",
		"0.0.0.0 ads.example",
		"example.net",
		"example.net##.ad",
		"||bad.com^$sitekey=abc123",
	}, "\n")
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	final, duplicates := optimizeRules(t, rules)
	if len(final) != 4 || duplicates != 0 {
		t.Fatalf("final=%v duplicates=%d", final, duplicates)
	}
	for _, want := range []string{
		"||ads.example^$third-party",
		"||example.com^$third-party",
		"||example.com/path/*",
		"@@||example.com/ok.js",
	} {
		found := false
		for _, rule := range final {
			if rule == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing %q in %v", want, final)
		}
	}
	if st.Rejected < 2 {
		t.Fatalf("rejected=%d", st.Rejected)
	}
}

func TestBareHostWithoutTerminatorIsRejected(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	if err := os.WriteFile(in, []byte("||bare.example\n||terminated.example^\n||ended.example|\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	if len(rules) != 2 {
		t.Fatalf("rules=%v, want exactly 2 accepted rules", rules)
	}
	for _, want := range []string{"||terminated.example^", "||ended.example|"} {
		found := false
		for _, got := range rules {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing %q in %v", want, rules)
		}
	}
	if st.ByReason["unterminated-host-rule"] != 1 {
		t.Fatalf("unterminated-host-rule=%d, want 1; reasons=%v", st.ByReason["unterminated-host-rule"], st.ByReason)
	}
}

func TestOptimizeKeepsDifferentMetadataScopes(t *testing.T) {
	rules := []string{
		"||scope.example^",
		"||scope.example^$~third-party",
		"||scope.example^$domain=publisher.example",
		"||scope.example/path^",
	}
	final, duplicates := optimizeRules(t, rules)
	if duplicates != 0 || len(final) != 4 {
		t.Fatalf("final=%v duplicates=%d", final, duplicates)
	}
	for _, want := range []string{
		"||scope.example^$third-party",
		"||scope.example^$~third-party",
		"||scope.example^$domain=publisher.example",
		"||scope.example/path^",
	} {
		found := false
		for _, rule := range final {
			if rule == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing %q in %v", want, final)
		}
	}
}

func TestNormalizeRejectsMultipleModifierDelimiters(t *testing.T) {
	for _, rule := range []string{
		"||example.com/path$unknown$third-party",
		"||example.com^$third-party$match-case",
		"|https://example.com/path$unknown$third-party",
	} {
		t.Run(rule, func(t *testing.T) {
			if got, reason, ok := normalize(rule); ok {
				t.Fatalf("normalize(%q) accepted malformed rule %q", rule, got)
			} else if reason != "unsupported-modifier" {
				t.Fatalf("normalize(%q) reason=%q, want unsupported-modifier", rule, reason)
			}
		})
	}
}

func TestModifierHandling(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	input := strings.Join([]string{
		"||track.example^$third-party",
		"@@||safe.example^$~third-party",
		"||scopea.example^$domain=foo.example|~bar.example",
		"||scopeb.example^$domain=~bar.example|foo.example",
		"||nocase.example^$match-case",
		"||sitekeyed.example^$sitekey=abc123",
		"||activation.example^$document",
		"||collapsed.example^$collapse",
		"||duplicate-mod.example^$third-party,third-party",
		"||conflict-mod.example^$third-party,~third-party",
		"@@0.0.0.0 exception-hosts.example",
		"@@127.0.0.1 exception-hosts2.example",
		"||duplicate-domain.example^$domain=foo.example|foo.example",
	}, "\n")
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	final, _ := optimizeRules(t, rules)

	present := map[string]bool{}
	for _, rule := range final {
		present[rule] = true
	}
	for _, want := range []string{
		"||track.example^$third-party",
		"@@||safe.example^$~third-party",
		"||nocase.example^$match-case",
	} {
		if !present[want] {
			t.Fatalf("missing %q in %v", want, final)
		}
	}

	var scopeASuffix, scopeBSuffix string
	for _, rule := range final {
		if strings.HasPrefix(rule, "||scopea.example^$") {
			scopeASuffix = strings.TrimPrefix(rule, "||scopea.example^")
		}
		if strings.HasPrefix(rule, "||scopeb.example^$") {
			scopeBSuffix = strings.TrimPrefix(rule, "||scopeb.example^")
		}
	}
	if scopeASuffix == "" || scopeASuffix != scopeBSuffix {
		t.Fatalf("expected identical canonicalized domain= suffix, got %q vs %q", scopeASuffix, scopeBSuffix)
	}
	if got := st.ByReason["unsupported-modifier"]; got != 6 {
		t.Fatalf("unsupported-modifier=%d, want 6; reasons=%v", got, st.ByReason)
	}
}

func TestOptimizeDeduplicatesAfterThirdPartyGuard(t *testing.T) {
	// Merging many source lists commonly yields both a bare "||host^" rule
	// from one list and an already-"$third-party" tagged copy of the same
	// rule from another. The guard must run before dedup so these collapse
	// into a single output line instead of surviving as two distinct
	// pre-guard strings that both transform into an undetected duplicate.
	rules := []string{
		"||dup.example^",
		"||dup.example^$third-party",
		"||other.example^",
	}
	final, duplicates := optimizeRules(t, rules)
	if duplicates != 1 {
		t.Fatalf("duplicates=%d, want 1 (final=%v)", duplicates, final)
	}
	if len(final) != 2 {
		t.Fatalf("final=%v, want 2 rules", final)
	}
	present := map[string]bool{}
	for _, rule := range final {
		present[rule] = true
	}
	for _, want := range []string{"||dup.example^$third-party", "||other.example^$third-party"} {
		if !present[want] {
			t.Fatalf("missing %q in %v", want, final)
		}
	}
	// The literal duplicate line must not appear twice in the output.
	count := 0
	for _, rule := range final {
		if rule == "||dup.example^$third-party" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("||dup.example^$third-party appears %d times in %v, want 1", count, final)
	}
}

func TestOptimizeThirdPartyGuardMatchesChromiumRule(t *testing.T) {
	rules := []string{
		"||bare.example^",
		"||ended.example|",
		"||path.example/track",
		"||already.example^$third-party",
		"@@||allow.example^",
	}
	final, duplicates := optimizeRules(t, rules)
	if duplicates != 0 || len(final) != len(rules) {
		t.Fatalf("final=%v duplicates=%d", final, duplicates)
	}
	present := map[string]bool{}
	for _, rule := range final {
		present[rule] = true
	}
	for _, want := range []string{
		"||bare.example^$third-party",
		"||ended.example|",
		"||path.example/track",
		"||already.example^$third-party",
		"@@||allow.example^",
	} {
		if !present[want] {
			t.Fatalf("missing %q in %v", want, final)
		}
	}
}

func TestDomainListRejectsConflictingScope(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	input := strings.Join([]string{
		"||conflict.example^$domain=foo.example|~foo.example",
		"||ok.example^$domain=foo.example|~bar.example",
	}, "\n")
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	if len(rules) != 1 || st.ByReason["unsupported-modifier"] != 1 {
		t.Fatalf("rules=%v reasons=%v", rules, st.ByReason)
	}
	if rules[0] != "||ok.example^$domain=~bar.example|foo.example" {
		t.Fatalf("unexpected surviving rule: %q", rules[0])
	}
}

func TestOptimizeIsIdempotent(t *testing.T) {
	rules := []string{
		"||a.example^",
		"||a.example/path^",
		"||a.example^$domain=b.example",
		"@@||a.example/allowed.js",
		"||c.example^$third-party",
		"||d.example/x?y=1",
	}
	first, _ := optimizeRules(t, rules)
	second, duplicatesAgain := optimizeRules(t, first)
	if duplicatesAgain != 0 {
		t.Fatalf("optimized output is not idempotent: second pass removed %d duplicates from %v", duplicatesAgain, first)
	}
	if len(second) != len(first) {
		t.Fatalf("rule count changed on second pass: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("rule text changed on second pass: %q vs %q", first[i], second[i])
		}
	}
}

func TestExceptionHostsEntryUsesUnsupportedExceptionReason(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	if err := os.WriteFile(in, []byte("@@0.0.0.0 exception-hosts.example\n@@127.0.0.1 exception-hosts2.example\n@@::1 exception-hosts3.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rules, st := readRules(t, in, rej)
	if len(rules) != 0 || st.Rejected != 3 || st.ByReason["unsupported-exception-rule"] != 3 {
		t.Fatalf("rules=%v stats=%+v", rules, st)
	}
	if st.ByReason["non-ascii-or-whitespace"] != 0 {
		t.Fatalf("unexpected non-ascii-or-whitespace rejection: %+v", st.ByReason)
	}
}

func TestRuleWhitespaceIsRejected(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	if err := os.WriteFile(in, []byte(" ||space.example^\n||ok.example^\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	if len(rules) != 1 || st.Rejected != 1 || st.ByReason["non-ascii-or-whitespace"] != 1 {
		t.Fatalf("rules=%v stats=%+v", rules, st)
	}
}

func TestElementTypeModifiers(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	input := strings.Join([]string{
		"||ads.example^$image,script",
		"||sorted.example^$xmlhttprequest,font",
		"||neg.example^$~image,~stylesheet",
		"||mixed.example^$script,~image",
		"||dup.example^$script,script",
		"||withtp.example^$object-subrequest,third-party,domain=foo.example",
		"||popup.example^$popup",
	}, "\n")
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	present := map[string]bool{}
	for _, r := range rules {
		present[r] = true
	}
	for _, want := range []string{
		"||ads.example^$image,script",
		"||sorted.example^$font,xmlhttprequest",
		"||neg.example^$~image,~stylesheet",
		"||withtp.example^$object-subrequest,third-party,domain=foo.example",
	} {
		if !present[want] {
			t.Fatalf("missing %q in %v", want, rules)
		}
	}
	// A rule that mixes positive and negative element types, or repeats one,
	// is order-dependent (or ambiguous) to canonicalize, so it must have been
	// rejected rather than silently accepted/approximated.
	for _, unwanted := range []string{"mixed.example", "dup.example"} {
		for _, r := range rules {
			if strings.Contains(r, unwanted) {
				t.Fatalf("rule for %q should have been rejected, got %q", unwanted, r)
			}
		}
	}
	if got := st.ByReason["unsupported-modifier"]; got != 3 {
		t.Fatalf("unsupported-modifier=%d, want 3 (mixed-polarity + duplicate + popup); reasons=%v", got, st.ByReason)
	}
}

func TestActivationTypeModifiersAreExceptionOnly(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	input := strings.Join([]string{
		"@@||safe.example^$document,genericblock",
		"||blocked.example^$document",           // not an exception rule: rejected
		"@@||neg.example^$~document",            // activation types aren't tristate: rejected
		"@@||both.example^$script,genericblock", // can't mix element and activation types
		"@@||css.example^$elemhide",             // stripped by the legacy engine: rejected
		"@@||generic.css^$generichide",          // stripped by the legacy engine: rejected
	}, "\n")
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	present := map[string]bool{}
	for _, r := range rules {
		present[r] = true
	}
	if !present["@@||safe.example^$document,genericblock"] {
		t.Fatalf("missing accepted activation-type exception rule in %v", rules)
	}
	if len(rules) != 1 {
		t.Fatalf("rules=%v, want exactly 1 accepted rule", rules)
	}
	if got := st.ByReason["unsupported-modifier"]; got != 5 {
		t.Fatalf("unsupported-modifier=%d, want 5; reasons=%v", got, st.ByReason)
	}
}

func TestElementTypeModifiersSurviveOptimize(t *testing.T) {
	// Optimize must not disturb resource-type/activation modifiers: the
	// third-party guard only ever applies to a completely bare "||host^" or
	// "||host|" pattern, never to one that already carries any "$" options.
	rules := []string{
		"||a.example^$script,image",
		"@@||b.example^$document",
	}
	final, duplicates := optimizeRules(t, rules)
	if duplicates != 0 || len(final) != 2 {
		t.Fatalf("final=%v duplicates=%d", final, duplicates)
	}
	present := map[string]bool{}
	for _, r := range final {
		present[r] = true
	}
	for _, want := range rules {
		if !present[want] {
			t.Fatalf("missing %q in %v", want, final)
		}
	}
}

func TestFullyAnchoredURLRules(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	input := strings.Join([]string{
		"|https://Example.COM/Ads.js",
		"@@|https://Example.COM/allowed.js|",
		"|https://Example.COM/track.js$third-party",
		"|http://Example.ORG/x",
		"|https://exa_mple.com/x",       // invalid host: rejected
		"|https://example.com/<script>", // disallowed character: rejected
	}, "\n")
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	present := map[string]bool{}
	for _, r := range rules {
		present[r] = true
	}
	for _, want := range []string{
		// The host is lower-cased (like the "||host" form), but the path
		// keeps its original case: paths are case-sensitive and hosts are
		// not, so only the host half is canonicalized.
		"|https://example.com/Ads.js",
		"@@|https://example.com/allowed.js|",
		"|https://example.com/track.js$third-party",
		"|http://example.org/x",
	} {
		if !present[want] {
			t.Fatalf("missing %q in %v", want, rules)
		}
	}
	if len(rules) != 4 {
		t.Fatalf("rules=%v, want exactly 4 accepted rules", rules)
	}
	if got := st.Rejected; got != 2 {
		t.Fatalf("rejected=%d, want 2; reasons=%v", got, st.ByReason)
	}
}

func TestFullyAnchoredURLHostCasingDeduplicates(t *testing.T) {
	// Two sources shipping the same fully-anchored rule with different host
	// casing must normalize to the same string and collapse to one rule.
	// ReadFileToSinkContext does not deduplicate: both rules are streamed to the
	// sink with the host lower-cased, and the external sorter then collapses
	// them into a single output line.
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	input := strings.Join([]string{
		"|https://Ads.Example.com/x",
		"|https://ads.example.com/x",
	}, "\n")
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, _ := readRules(t, in, rej)
	if len(rules) != 2 || rules[0] != "|https://ads.example.com/x" || rules[1] != "|https://ads.example.com/x" {
		t.Fatalf("rules=%v, want two canonicalized rules", rules)
	}
	final, duplicates := optimizeRules(t, rules)
	if duplicates != 1 || len(final) != 1 || final[0] != "|https://ads.example.com/x" {
		t.Fatalf("final=%v duplicates=%d", final, duplicates)
	}
}

func TestHostsEntriesRejectTrailingFields(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	if err := os.WriteFile(in, []byte("0.0.0.0 ads.example extra\n127.0.0.1 ads2.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, st := readRules(t, in, rej)
	if len(rules) != 1 || st.ByReason["invalid-host-entry"] != 1 {
		t.Fatalf("rules=%v reasons=%v", rules, st.ByReason)
	}
}

func TestReadFileToSinkStreamsRules(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	if err := os.WriteFile(in, []byte("||a.example^\n||b.example/path\n||a.example^\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []string
	st, err := ReadFileToSinkContext(context.Background(), in, rej, func(rule string) error {
		got = append(got, rule)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Read != 3 || st.Rejected != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if len(got) != 3 {
		t.Fatalf("got=%v, want 3 streamed rules", got)
	}
}

func TestReadFileToSinkAcceptsBOMOnlyAtFileStart(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rejected.txt")
	input := "\uFEFF||first.example^\n\uFEFF||second.example^\n"
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, stats := readRules(t, in, rej)
	if len(rules) != 1 || rules[0] != "||first.example^" {
		t.Fatalf("rules=%v, want only the first rule with the file-start BOM removed", rules)
	}
	if stats.Rejected != 1 || stats.ByReason["non-ascii-or-whitespace"] != 1 {
		t.Fatalf("stats=%+v, want the interior BOM rejected as non-ASCII", stats)
	}
}

func TestDomainAnchoredRulesRejectInternalOrRepeatedPipes(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rejected.txt")
	input := strings.Join([]string{
		"||internal-pipe.example/path|suffix",
		"||repeated-pipe.example/path||",
		"||valid-end-anchor.example/path|",
	}, "\n")
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, stats := readRules(t, in, rej)
	if len(rules) != 1 || rules[0] != "||valid-end-anchor.example/path|" {
		t.Fatalf("rules=%v, want only the rule with one trailing end anchor", rules)
	}
	if stats.Rejected != 2 {
		t.Fatalf("rejected=%d, want 2; reasons=%v", stats.Rejected, stats.ByReason)
	}
}

func TestNormalizeRejectsMalformedHostnameLabelsAndLengths(t *testing.T) {
	valid := []string{
		"||example.com^$third-party",
		"||a" + strings.Repeat("b", 61) + ".example^$third-party", // 62-byte label
	}
	for _, rule := range valid {
		if _, reason, ok := normalize(rule); !ok {
			t.Errorf("normalize(%q) rejected valid rule: %s", rule, reason)
		}
	}
	invalid := []string{
		"||-bad.example^$third-party",
		"||bad-.example^$third-party",
		"||good.example^$domain=-bad.example",
		"||good.example^$domain=bad-.example",
		"||good.example^$domain=" + strings.Repeat("a", 64) + ".example",
		"||" + strings.Repeat("a", 64) + ".example^$third-party",
		"||" + strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 62) + "^$third-party",
	}
	for _, rule := range invalid {
		if got, reason, ok := normalize(rule); ok {
			t.Errorf("normalize(%q) accepted malformed rule %q", rule, got)
		} else if reason == "" {
			t.Errorf("normalize(%q) rejected without a reason", rule)
		}
	}
}

func TestReadFileToSinkEnforcesExactLineLengthLimit(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rejected.txt")
	const prefix = "||example.com/"
	maxLine := prefix + strings.Repeat("a", maxRuleLineBytes-len(prefix))
	if len(maxLine) != maxRuleLineBytes {
		t.Fatalf("test setup produced %d-byte line, want %d", len(maxLine), maxRuleLineBytes)
	}
	if err := os.WriteFile(in, []byte(maxLine+"\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var accepted string
	stats, err := ReadFileToSinkContext(context.Background(), in, rej, func(rule string) error {
		accepted = rule
		return nil
	})
	if err != nil {
		t.Fatalf("exactly %d-byte line rejected: %v", maxRuleLineBytes, err)
	}
	if stats.Read != 1 || stats.Rejected != 0 || accepted != maxLine {
		t.Fatalf("stats=%+v accepted length=%d, want one accepted %d-byte rule", stats, len(accepted), maxRuleLineBytes)
	}

	if err := os.WriteFile(in, []byte(maxLine+"a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFileToSinkContext(context.Background(), in, rej, func(string) error { return nil }); err == nil || !strings.Contains(err.Error(), "line exceeds") {
		t.Fatalf("line longer than %d bytes error=%v, want line-limit error", maxRuleLineBytes, err)
	}
}

func TestReadFileToSinkFlushesRejectedReportOnScanError(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rejected.txt")
	input := "||unterminated.example\n" + strings.Repeat("x", maxRuleLineBytes+1) + "\n"
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadFileToSinkContext(context.Background(), in, rej, func(string) error { return nil }); err == nil || !strings.Contains(err.Error(), "line exceeds") {
		t.Fatalf("ReadFileToSinkContext error=%v, want line-limit error", err)
	}
	report, err := os.ReadFile(rej)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(report), "# line\treason\trule\n") || !strings.Contains(string(report), "1\tunterminated-host-rule\t||unterminated.example\n") {
		t.Fatalf("rejected report lost buffered diagnostics after scan error: %q", report)
	}
}

func TestSanitizeReportRemovesControlBytesAndRepairsInvalidUTF8(t *testing.T) {
	input := string([]byte{'a', '\t', 'b', 0, 0x1b, '[', '3', '1', 'm', '\r', '\n', 0xff}) + "safe\u202Espoof\u200B"
	got := sanitizeReport(input)
	if !strings.Contains(got, "a b  [31m  ") || !strings.Contains(got, "\uFFFD") {
		t.Fatalf("sanitizeReport()=%q, want readable text and replacement rune", got)
	}
	if strings.ToValidUTF8(got, "\uFFFD") != got {
		t.Fatalf("sanitizeReport() returned invalid UTF-8: %q", got)
	}
	for _, r := range got {
		if !unicode.IsPrint(r) {
			t.Fatalf("sanitizeReport() retained non-printing character U+%04X in %q", r, got)
		}
	}
	if strings.Contains(got, "\u202E") || strings.Contains(got, "\u200B") {
		t.Fatalf("sanitizeReport() retained bidi/zero-width formatting in %q", got)
	}
}

func TestFullyAnchoredURLRequiresEncodingLiteralDollar(t *testing.T) {
	if got, reason, ok := normalize("|https://example.com/price$sale.js|"); ok {
		t.Fatalf("normalize accepted raw dollar in URL tail as %q", got)
	} else if reason != "unsupported-modifier" {
		t.Fatalf("raw-dollar rejection reason=%q, want unsupported-modifier", reason)
	}
	const encoded = "|https://example.com/price%24sale.js|"
	if got, reason, ok := normalize(encoded); !ok || got != encoded || reason != "" {
		t.Fatalf("normalize(%q) = %q, %q, %v; want unchanged accepted rule", encoded, got, reason, ok)
	}
}

func TestReadFileToSinkContextStopsBetweenLinesAndCommitsPartialReport(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rejected.txt")
	input := "||unterminated.example\n||accepted.example^\n||later.example^\n"
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stored := 0
	stats, err := ReadFileToSinkContext(ctx, in, rej, func(string) error {
		stored++
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadFileToSinkContext error=%v, want context.Canceled", err)
	}
	if stats.Read != 2 || stats.Rejected != 1 || stored != 1 {
		t.Fatalf("stats=%+v stored=%d, want 2 lines read, 1 rejected, and 1 stored", stats, stored)
	}
	report, readErr := os.ReadFile(rej)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(report), "# line\treason\trule\n") || !strings.Contains(string(report), "1\tunterminated-host-rule\t||unterminated.example\n") {
		t.Fatalf("partial rejected report was not committed on cancellation: %q", report)
	}
}

// A host-only anchored URL rule without an end anchor is a prefix match that
// would also block unrelated hosts such as "ads.example.evil.example". It must
// be rejected the same way an unterminated "||host" rule is, while an explicit
// end anchor or a path keeps the rule accepted.
func TestAnchoredHostOnlyRuleRequiresTerminator(t *testing.T) {
	for _, rule := range []string{
		"|https://ads.example",
		"|http://ads.example",
		"|https://ads.example$third-party",
		"@@|https://ads.example",
	} {
		if got, reason, ok := normalize(rule); ok || reason != "unterminated-host-rule" {
			t.Fatalf("normalize(%q)=(%q,%q,%v), want unterminated-host-rule rejection", rule, got, reason, ok)
		}
	}
	for _, rule := range []string{
		"|https://ads.example|",
		"|https://ads.example/",
		"|https://ads.example/x",
		"|https://ads.example|$third-party",
	} {
		if _, reason, ok := normalize(rule); !ok {
			t.Fatalf("normalize(%q) rejected with %q, want accepted", rule, reason)
		}
	}
}
