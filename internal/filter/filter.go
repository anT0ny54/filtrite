package filter

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"filtrite/internal/pathutil"
)

const maxRuleLineBytes = 2 << 20

// utf8BOM is the byte-order mark that may legitimately open a file.
var utf8BOM = []byte("\uFEFF")

type Stats struct {
	Read     int
	Rejected int
	ByReason map[string]int
}

type RuleSink func(string) error

// ReadFileToSinkContext parses and normalizes one input file without retaining
// its accepted rules. The sink owns downstream storage, which lets the
// production build use an external sorter instead of a process-wide map and
// full in-memory rule slice. It checks ctx between input lines and once more at
// EOF, so a canceled build stops parsing promptly instead of finishing a large
// source before sorting. Any rejected-report records buffered before
// cancellation are still finalized.
func ReadFileToSinkContext(ctx context.Context, input, rejectedPath string, sink RuleSink) (stats Stats, returnErr error) {
	if err := ctx.Err(); err != nil {
		return Stats{}, fmt.Errorf("read %s canceled: %w", input, err)
	}
	if sink == nil {
		return Stats{}, fmt.Errorf("rule sink is nil")
	}
	in, err := os.Open(input)
	if err != nil {
		return Stats{}, fmt.Errorf("open %s: %w", input, err)
	}
	defer in.Close()

	reportDir := filepath.Dir(rejectedPath)
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		return Stats{}, fmt.Errorf("create rejected report directory: %w", err)
	}
	// Build the report beside its destination and atomically replace the final
	// path. Opening an existing report with os.Create would truncate every
	// hard link to the same inode, including files outside the build tree.
	rejFile, err := os.CreateTemp(reportDir, "."+filepath.Base(rejectedPath)+".tmp-*")
	if err != nil {
		return Stats{}, fmt.Errorf("create rejected report: %w", err)
	}
	rejTempPath := rejFile.Name()
	rejInfo, err := rejFile.Stat()
	if err != nil {
		_ = rejFile.Close()
		_ = os.Remove(rejTempPath)
		return Stats{}, fmt.Errorf("inspect temporary rejected report: %w", err)
	}
	reportCommitted := false
	rej := bufio.NewWriterSize(rejFile, 64<<10)
	// Flush and close on every return path. A scan or sink error should not
	// discard rejected rules buffered before the failure; commit that partial
	// report too, while still surfacing any failure to flush, close, chmod, or
	// atomically replace the destination.
	defer func() {
		var finalizeErr error
		if err := rej.Flush(); err != nil {
			finalizeErr = errors.Join(finalizeErr, fmt.Errorf("write rejected report: %w", err))
		}
		if err := rejFile.Chmod(0o644); err != nil {
			finalizeErr = errors.Join(finalizeErr, fmt.Errorf("set rejected report permissions: %w", err))
		}
		if err := rejFile.Close(); err != nil {
			finalizeErr = errors.Join(finalizeErr, fmt.Errorf("close rejected report: %w", err))
		}
		if finalizeErr == nil {
			// The descriptor was closed and chmodded above; PublishTemp rejects a
			// temporary path that was replaced by a symlink, special file, or
			// unrelated hard link before renaming it over the report.
			if err := pathutil.PublishTemp("temporary rejected report", rejTempPath, rejectedPath, rejInfo); err != nil {
				finalizeErr = fmt.Errorf("replace rejected report: %w", err)
			} else {
				reportCommitted = true
			}
		}
		if !reportCommitted {
			_ = os.Remove(rejTempPath)
		}
		returnErr = errors.Join(returnErr, finalizeErr)
	}()

	if _, err := rej.WriteString("# line\treason\trule\n"); err != nil {
		return Stats{}, fmt.Errorf("write rejected report header: %w", err)
	}

	stats = Stats{ByReason: make(map[string]int)}
	sc := bufio.NewScanner(in)
	// Leave room for the delimiter (and optional CRLF), then enforce the
	// content limit after ScanLines has removed the line ending.
	sc.Buffer(make([]byte, 64<<10), maxRuleLineBytes+2)
	for lineNo := 1; ; lineNo++ {
		if err := ctx.Err(); err != nil {
			return stats, fmt.Errorf("read %s canceled: %w", input, err)
		}
		if !sc.Scan() {
			break
		}
		// Inspect the scanner's byte buffer directly. Comments and blank lines
		// make up much of a typical list and are skipped without copying; a
		// string is allocated only for lines that are actually normalized.
		raw := sc.Bytes()
		if len(raw) > maxRuleLineBytes {
			return stats, fmt.Errorf("scan %s: line exceeds %d bytes", input, maxRuleLineBytes)
		}
		stats.Read++
		// Only a file-start BOM is ignorable. A BOM at the start of any later
		// rule is an unexpected non-ASCII character and must be rejected.
		if lineNo == 1 {
			raw = bytes.TrimPrefix(raw, utf8BOM)
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] == '!' {
			continue
		}

		rawLine := string(raw)
		rule, reason, ok := normalize(rawLine)
		if !ok {
			stats.Rejected++
			stats.ByReason[reason]++
			// Written part by part: a source can have hundreds of thousands of
			// rejected lines, and building a concatenated string for each one
			// would allocate needlessly. lineNo is the 1-based source line.
			if err := writeRejectedLine(rej, lineNo, reason, rawLine); err != nil {
				return stats, fmt.Errorf("write rejected report: %w", err)
			}
			continue
		}
		if err := sink(rule); err != nil {
			return stats, fmt.Errorf("store normalized rule from %s: %w", input, err)
		}
	}
	if err := sc.Err(); err != nil {
		return stats, fmt.Errorf("scan %s: %w", input, err)
	}
	if err := ctx.Err(); err != nil {
		return stats, fmt.Errorf("read %s canceled: %w", input, err)
	}
	return stats, nil
}

// writeRejectedLine appends one "line<TAB>reason<TAB>rule" record to the
// rejected-rule report. Each field is written separately and the line number
// is formatted into a stack buffer, so no string is built per rejected line.
func writeRejectedLine(w *bufio.Writer, lineNo int, reason, rawLine string) error {
	var num [20]byte
	if _, err := w.Write(strconv.AppendInt(num[:0], int64(lineNo), 10)); err != nil {
		return err
	}
	for _, field := range [...]string{"\t", reason, "\t", sanitizeReport(rawLine), "\n"} {
		if _, err := w.WriteString(field); err != nil {
			return err
		}
	}
	return nil
}

func optimizeRule(rule string) string {
	if isBareDomainBlock(rule) {
		return rule + "$third-party"
	}
	return rule
}

func isBareDomainBlock(rule string) bool {
	if !strings.HasPrefix(rule, "||") || !strings.HasSuffix(rule, "^") {
		return false
	}
	// validDomain already rejects every separator character (/?#^|), so the
	// host slice is validated directly without a redundant character scan.
	host := rule[2 : len(rule)-1]
	return validDomain(host)
}

// unsupportedMarkers are the cosmetic, scriptlet and procedural-filter
// markers rejected by normalize. scripts/validate.sh mirrors this list.
var unsupportedMarkers = [...]string{
	"##", "#@#", "#?#", "#$#", "#%#", "#^#", "#@%?#",
	"+js(", ":has-text(", ":contains(", ":matches-css(", ":xpath(", ":style(",
}

// hostsPrefixes are the canonical hosts-file addresses (with the single
// separating space) accepted by normalize.
var hostsPrefixes = [...]string{"0.0.0.0 ", "127.0.0.1 ", "::1 "}

func normalize(line string) (string, string, bool) {
	if !utf8.ValidString(line) {
		return "", "invalid-utf8", false
	}
	// Every cosmetic/scriptlet marker contains one of these three bytes.
	// Avoid the full marker scan for the overwhelmingly common network-rule case.
	if strings.ContainsAny(line, "#+:") {
		for _, marker := range unsupportedMarkers {
			if strings.Contains(line, marker) {
				return "", "unsupported-cosmetic-scriptlet", false
			}
		}
	}
	// Strip the exception prefix before the regex and metadata checks, so that
	// "@@/regex/" and "@@[Adblock ...]" report their specific reasons instead of
	// falling through to a generic exception or whitespace rejection.
	exception := false
	if strings.HasPrefix(line, "@@") {
		exception = true
		line = line[2:]
		if line == "" {
			return "", "unsupported-exception-rule", false
		}
	}
	if len(line) >= 2 && line[0] == '/' && line[len(line)-1] == '/' {
		return "", "regex-filter", false
	}
	if len(line) >= 8 && strings.EqualFold(line[:8], "[adblock") {
		return "", "metadata", false
	}

	// Hosts-file records legitimately contain a separator; only accept the
	// canonical address + exactly one hostname so extra fields are not ignored.
	// An exception-prefixed hosts record is not representable as a block rule,
	// so reject it before generic character validation can report a different
	// reason.
	for _, prefix := range hostsPrefixes {
		if strings.HasPrefix(line, prefix) {
			if exception {
				return "", "unsupported-exception-rule", false
			}
			// prefix was already confirmed by HasPrefix above and is pure
			// ASCII, so slice instead of re-scanning with TrimPrefix.
			host := line[len(prefix):]
			// validDomain rejects the empty string and every byte outside [A-Za-z0-9.-],
			// so it already rejects the spaces and tabs an extra field would introduce.
			if validDomain(host) {
				return "||" + strings.ToLower(host) + "^", "", true
			}
			return "", "invalid-host-entry", false
		}
	}

	// Byte-level range scan: utf8.ValidString above guarantees valid UTF-8,
	// and every byte of a multi-byte rune is > 0x7e, so checking bytes is
	// equivalent to the rune range check but skips rune decoding.
	for i := 0; i < len(line); i++ {
		if line[i] < 0x21 || line[i] > 0x7e {
			return "", "non-ascii-or-whitespace", false
		}
	}

	rule, reason, ok := normalizeNetwork(line, exception)
	if !ok {
		if reason != "" {
			return "", reason, false
		}
		if exception {
			return "", "unsupported-exception-rule", false
		}
		return "", "unsupported-network-rule", false
	}
	if exception {
		return "@@" + rule, "", true
	}
	return rule, "", true
}

func normalizeNetwork(line string, exception bool) (string, string, bool) {
	pattern := line
	modSuffix := ""
	if idx := strings.LastIndexByte(line, '$'); idx >= 0 {
		pattern = line[:idx]
		// The single '$' delimiter separates the URL pattern from modifiers.
		// Treating the last '$' as the separator would let malformed rules
		// such as "||example.com/path$unknown$third-party" retain an extra
		// delimiter in the pattern and reach Chromium's converter unchanged.
		if strings.Contains(pattern, "$") {
			return "", "unsupported-modifier", false
		}
		suffix, ok := parseModifiers(line[idx+1:], exception)
		if !ok {
			return "", "unsupported-modifier", false
		}
		modSuffix = suffix
	}

	if strings.HasPrefix(pattern, "||") {
		x := pattern[2:]
		pos := strings.IndexAny(x, "/?#^|")
		host, rest := x, ""
		if pos >= 0 {
			host, rest = x[:pos], x[pos:]
		}
		if !validDomain(host) {
			return "", "", false
		}
		// A vertical bar is only an end anchor in domain-anchored network
		// rules. Reject internal pipes and multiple trailing anchors.
		if strings.Contains(rest, "|") && (!strings.HasSuffix(rest, "|") || strings.Contains(strings.TrimSuffix(rest, "|"), "|")) {
			return "", "", false
		}
		// A domain-only rule needs a terminator ("^" or a trailing "|") so it
		// cannot match arbitrarily far beyond the host.
		if rest == "" {
			return "", "unterminated-host-rule", false
		}
		return "||" + strings.ToLower(host) + rest + modSuffix, "", true
	}

	if strings.HasPrefix(pattern, "|https://") || strings.HasPrefix(pattern, "|http://") {
		hasEnd := strings.HasSuffix(pattern, "|")
		plain := strings.TrimSuffix(strings.TrimPrefix(pattern, "|"), "|")
		schemeEnd := strings.Index(plain, "://") + 3
		scheme, afterScheme := plain[:schemeEnd], plain[schemeEnd:]
		pos := strings.IndexAny(afterScheme, "/?#")
		host, tail := afterScheme, ""
		if pos >= 0 {
			host, tail = afterScheme[:pos], afterScheme[pos:]
		}
		if !validDomain(host) {
			return "", "", false
		}
		// The tail is restricted to the same conservative printable-ASCII
		// subset scripts/validate.sh accepts (anchoredURLChars below), so a
		// rule emitted here can never fail validation later and abort a
		// release build. Every '%' must additionally start a well-formed
		// two-digit hex escape. This also rejects the raw < > \ ^ | [ ] {
		// } " ' characters the validator (and Chromium's URL grammar)
		// cannot represent.
		if !validAnchoredTail(tail) {
			return "", "", false
		}
		// A host-only anchored rule without an end anchor ("|https://host") is a
		// bare prefix match: it would also match "https://host.evil/". Apply the
		// same terminator requirement as the "||host" branch.
		if tail == "" && !hasEnd {
			return "", "unterminated-host-rule", false
		}
		// Hostnames are case-insensitive, and GURL lower-cases the host
		// component of every request URL before matching regardless of
		// $match-case, so canonicalizing it here (like the "||host" branch
		// above already does) is always safe and lets rules that only
		// differ in host casing collapse into a single output line.
		canonical := scheme + strings.ToLower(host) + tail
		if hasEnd {
			return "|" + canonical + "|" + modSuffix, "", true
		}
		return "|" + canonical + modSuffix, "", true
	}
	return "", "", false
}

// anchoredURLChars is the canonical Go-side set of printable-ASCII
// characters allowed in anchored-URL tails. scripts/validate.sh maintains a
// separate mirror for generated-output checks; keep that mirror in sync.
const anchoredURLChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._~!&()*+,;=:@%/?#-"

var anchoredURLCharSet = func() [utf8.RuneSelf]bool {
	var set [utf8.RuneSelf]bool
	for i := 0; i < len(anchoredURLChars); i++ {
		set[anchoredURLChars[i]] = true
	}
	return set
}()

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// validAnchoredTail reports whether every byte of tail is in the shared
// anchored-URL charset and every '%' introduces a two-digit hex escape.
func validAnchoredTail(tail string) bool {
	for i := 0; i < len(tail); i++ {
		c := tail[i]
		if c >= utf8.RuneSelf || !anchoredURLCharSet[c] {
			return false
		}
		if c == '%' {
			if i+2 >= len(tail) || !isHexByte(tail[i+1]) || !isHexByte(tail[i+2]) {
				return false
			}
			i += 2
		}
	}
	return true
}

// elementTypeOptions are the resource-type keywords Chromium's legacy
// subresource_filter rule_parser recognizes as tristate ElementType options
// (see components/subresource_filter/tools/rule_parser/rule_parser.cc). Each
// one may appear negated (e.g. "~image"), but a single rule may not mix
// positive and negative element types: which sign is used first decides
// whether the unspecified types start out included or excluded, so only a
// uniform sign per rule keeps the result independent of token order and
// therefore safe to canonicalize by sorting.
var elementTypeOptions = map[string]struct{}{
	"script": {}, "image": {}, "stylesheet": {}, "object": {},
	"xmlhttprequest": {}, "object-subrequest": {}, "subdocument": {},
	"ping": {}, "media": {}, "font": {}, "websocket": {}, "other": {},
}

// activationTypeOptions are the ActivationType keywords, which the upstream
// parser marks whitelist-only (FLAG_IS_WHITELIST_ONLY) and non-tristate: they
// may only appear on "@@" exception rules and never negated. CSS-related
// activation types are intentionally omitted because the legacy engine strips
// them. Each one simply ORs a bit into the rule, independent of every other
// option, so any subset of them can be safely reordered/sorted.
var activationTypeOptions = map[string]struct{}{
	"document": {}, "genericblock": {},
}

// parseModifiers accepts only modifiers supported by the legacy Chromium
// rule parser for the subset this project intentionally emits. Duplicate or
// conflicting modifiers are rejected instead of being resolved implicitly.
func parseModifiers(opts string, exception bool) (string, bool) {
	if opts == "" {
		return "", false
	}
	// third-party and domain may each appear once; plain flags avoid
	// allocating a per-rule map.
	var thirdParty, domains string
	var matchCase, thirdPartySeen, domainSeen bool

	// Resource-type (ElementType) options: same-sign-only, see comment above.
	// At most 12 names exist, so a linear duplicate scan beats a map.
	var typeNegated bool
	var typeNames []string

	// Whitelist-only ActivationType options: never negated, plain set union.
	var activationNames []string

	for _, token := range strings.Split(opts, ",") {
		if token == "" {
			return "", false
		}
		negated := strings.HasPrefix(token, "~")
		nameValue := token
		if negated {
			nameValue = token[1:]
			if nameValue == "" {
				return "", false
			}
		}

		name, value, hasValue := nameValue, "", false
		if i := strings.IndexByte(nameValue, '='); i >= 0 {
			name, value, hasValue = nameValue[:i], nameValue[i+1:], true
		}

		if _, ok := elementTypeOptions[name]; ok {
			// Values aren't valid on ElementType options, and mixing them
			// with ActivationType options in the same rule isn't a pattern
			// real filter lists use, so it's rejected rather than guessed at.
			if hasValue || len(activationNames) > 0 {
				return "", false
			}
			if slices.Contains(typeNames, name) {
				return "", false
			}
			if len(typeNames) == 0 {
				typeNegated = negated
			} else if typeNegated != negated {
				return "", false
			}
			typeNames = append(typeNames, name)
			continue
		}

		if _, ok := activationTypeOptions[name]; ok {
			if hasValue || negated || len(typeNames) > 0 || !exception {
				return "", false
			}
			if slices.Contains(activationNames, name) {
				return "", false
			}
			activationNames = append(activationNames, name)
			continue
		}

		switch name {
		case "third-party":
			// thirdPartySeen rejects both "third-party,third-party" and
			// "third-party,~third-party": "~" is stripped before the switch,
			// so both signs share the name.
			if hasValue || thirdPartySeen {
				return "", false
			}
			thirdPartySeen = true
			if negated {
				thirdParty = "~third-party"
			} else {
				thirdParty = "third-party"
			}
		case "match-case":
			if negated || hasValue || matchCase {
				return "", false
			}
			matchCase = true
		case "domain":
			if negated || !hasValue || value == "" || domainSeen {
				return "", false
			}
			domainSeen = true
			canonical, ok := canonicalDomainList(value)
			if !ok {
				return "", false
			}
			domains = canonical
		default:
			return "", false
		}
	}

	var parts []string
	if len(typeNames) > 0 {
		slices.Sort(typeNames)
		prefix := ""
		if typeNegated {
			prefix = "~"
		}
		for _, n := range typeNames {
			parts = append(parts, prefix+n)
		}
	}
	if len(activationNames) > 0 {
		slices.Sort(activationNames)
		parts = append(parts, activationNames...)
	}
	if thirdParty != "" {
		parts = append(parts, thirdParty)
	}
	if matchCase {
		parts = append(parts, "match-case")
	}
	if domains != "" {
		parts = append(parts, "domain="+domains)
	}
	// opts is non-empty and every token either appends a part or returns
	// early, so parts is never empty here.
	return "$" + strings.Join(parts, ","), true
}

// Chromium canonicalizes domain filters by decreasing domain length and then
// lexicographically within equal-length groups. Matching that order makes
// generated output stable and aligns with the converter's own representation.
func canonicalDomainList(value string) (string, bool) {
	entries := strings.Split(value, "|")
	// base is the canonical entry without its "~" prefix, precomputed once
	// so the sort comparator below does not allocate on every comparison.
	type domainEntry struct {
		canonical string
		base      string
	}
	out := make([]domainEntry, 0, len(entries))
	// A repeated base domain is always rejected, whether it is an exact
	// duplicate ("a.example|a.example") or an include/exclude conflict
	// ("a.example|~a.example"), so a single set covers both cases.
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		exclude := ""
		domain := entry
		if strings.HasPrefix(domain, "~") {
			exclude = "~"
			domain = domain[1:]
		}
		if !validDomain(domain) {
			return "", false
		}
		base := strings.ToLower(domain)
		if _, dup := seen[base]; dup {
			return "", false
		}
		seen[base] = struct{}{}
		out = append(out, domainEntry{canonical: exclude + base, base: base})
	}
	slices.SortFunc(out, func(a, b domainEntry) int {
		if len(a.base) != len(b.base) {
			return len(b.base) - len(a.base)
		}
		return strings.Compare(a.base, b.base)
	})
	joined := make([]string, len(out))
	for i := range out {
		joined[i] = out[i].canonical
	}
	return strings.Join(joined, "|"), true
}

func validDomain(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	// Single pass without splitting (no per-call allocation; this runs for
	// every candidate rule). Empty labels (leading/trailing dot, "..") fail
	// the label-length check; any byte outside [A-Za-z0-9-] is rejected, which
	// also covers the separators "/?#^|". Case is preserved here; callers
	// lower-case.
	labels, start := 0, 0
	allNumeric := true
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] != '.' {
			c := s[i]
			switch {
			case c >= '0' && c <= '9':
			case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-':
				allNumeric = false
			default:
				return false
			}
			continue
		}
		if n := i - start; n == 0 || n > 63 || s[start] == '-' || s[i-1] == '-' {
			return false
		}
		labels++
		start = i + 1
	}
	return labels >= 2 && !allNumeric
}

func sanitizeReport(s string) string {
	// Most rejected rules are printable ASCII. Those bytes are already valid
	// UTF-8 and survive the mapping below unchanged, so return them as-is and
	// skip two allocations per rejected line.
	if isPrintableASCII(s) {
		return s
	}
	// Rejection reports may contain arbitrary bytes from downloaded lists.
	// Keep printable Unicode, replace malformed UTF-8, and strip non-printing
	// characters (including control bytes, bidi formatting, NUL, and terminal
	// escape sequences) so reports stay readable when inspected.
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}

// isPrintableASCII reports whether every byte of s is in the printable ASCII
// range 0x20-0x7e (space through tilde).
func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}
