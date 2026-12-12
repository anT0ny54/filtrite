package filter

import "testing"

// TestExceptionPrefixedRejectionsKeepSpecificReasons guards the ordering in
// normalize: the "@@" prefix is stripped before the regex and metadata checks,
// so an exception-prefixed regex or metadata line is reported with the same
// reason as its block-rule form rather than a generic or whitespace reason.
func TestExceptionPrefixedRejectionsKeepSpecificReasons(t *testing.T) {
	tests := []struct {
		line       string
		wantReason string
	}{
		{line: "/ads\\.js/", wantReason: "regex-filter"},
		{line: "@@/ads\\.js/", wantReason: "regex-filter"},
		{line: "[Adblock Plus 2.0]", wantReason: "metadata"},
		{line: "@@[Adblock Plus 2.0]", wantReason: "metadata"},
		{line: "@@", wantReason: "unsupported-exception-rule"},
	}
	for _, tt := range tests {
		t.Run(tt.line, func(t *testing.T) {
			got, reason, ok := normalize(tt.line)
			if ok {
				t.Fatalf("normalize(%q) accepted malformed rule %q", tt.line, got)
			}
			if reason != tt.wantReason {
				t.Fatalf("normalize(%q) reason=%q, want %q", tt.line, reason, tt.wantReason)
			}
		})
	}
}
