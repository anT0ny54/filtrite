package filter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestReadFileToSinkReportsPhysicalLineNumbers mixes a BOM, "!" comments,
// blank lines, indented "!" comments, CRLF endings, and rejected rules.
// Rejected report entries must carry the physical source line number. "!"
// comments and blank lines count toward Read without being reported, while a
// "#" line is not a comment in this format and is reported as rejected.
func TestReadFileToSinkReportsPhysicalLineNumbers(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.txt")
	rej := filepath.Join(dir, "rej.txt")
	input := "\uFEFF! header\n" +
		"\n" +
		"   # hosts-style comment\r\n" +
		"  ! indented comment\n" +
		"||ok.example^\r\n" +
		"||bad.example##.ad\n" +
		"\t\n" +
		"||also.example/x\n"
	if err := os.WriteFile(in, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []string
	stats, err := ReadFileToSinkContext(context.Background(), in, rej, func(rule string) error {
		got = append(got, rule)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"||ok.example^", "||also.example/x"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rules=%q, want %q", got, want)
	}
	if stats.Read != 8 || stats.Rejected != 2 {
		t.Fatalf("stats=%+v, want Read=8 Rejected=2", stats)
	}

	report, err := os.ReadFile(rej)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(report), "\n"), "\n")
	want := []string{
		"# line\treason\trule",
		"3\tnon-ascii-or-whitespace\t   # hosts-style comment",
		"6\tunsupported-cosmetic-scriptlet\t||bad.example##.ad",
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("rejected report=%q, want %q", lines, want)
	}
	if info, err := os.Stat(rej); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("rejected report permissions=%v err=%v, want 0644", info, err)
	}
}

func TestReadFileToSinkDoesNotTruncateExternalHardLinkToReport(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "input.txt")
	report := filepath.Join(dir, "rejected.txt")
	external := filepath.Join(dir, "external.txt")
	if err := os.WriteFile(input, []byte("||bad.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const sentinel = "preserve external data\n"
	if err := os.WriteFile(external, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(external, report); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}

	if _, err := ReadFileToSinkContext(context.Background(), input, report, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(external); err != nil || string(got) != sentinel {
		t.Fatalf("external hard-link target changed: got=%q err=%v", got, err)
	}
	got, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "# line\treason\trule\n") || !strings.Contains(string(got), "1\tunterminated-host-rule\t||bad.example\n") {
		t.Fatalf("replacement report is incomplete: %q", got)
	}
}

func TestReadFileToSinkRejectsReplacedRejectedReportTemporaryPath(t *testing.T) {
	for _, replacement := range []string{"symlink", "hardlink"} {
		t.Run(replacement, func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, "input.txt")
			report := filepath.Join(dir, "rejected.txt")
			external := filepath.Join(dir, "external.txt")
			if err := os.WriteFile(input, []byte("||bad.example##.ad\n||good.example^\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			const sentinel = "preserve external report target\n"
			if err := os.WriteFile(external, []byte(sentinel), 0o600); err != nil {
				t.Fatal(err)
			}
			const previousReport = "preserve previous report\n"
			if err := os.WriteFile(report, []byte(previousReport), 0o644); err != nil {
				t.Fatal(err)
			}

			replaced := false
			_, err := ReadFileToSinkContext(context.Background(), input, report, func(string) error {
				matches, globErr := filepath.Glob(filepath.Join(dir, ".rejected.txt.tmp-*"))
				if globErr != nil {
					return globErr
				}
				if len(matches) != 1 {
					return fmt.Errorf("found %d rejected-report temporary files, want one", len(matches))
				}
				tmpPath := matches[0]
				if err := os.Remove(tmpPath); err != nil {
					return err
				}
				if replacement == "symlink" {
					if err := os.Symlink(external, tmpPath); err != nil {
						return err
					}
				} else if err := os.Link(external, tmpPath); err != nil {
					return err
				}
				replaced = true
				return nil
			})
			if !replaced {
				t.Fatal("sink did not replace the temporary rejected report")
			}
			if err == nil || !strings.Contains(err.Error(), "temporary rejected report") {
				t.Fatalf("ReadFileToSinkContext error=%v, want temporary-report identity rejection", err)
			}
			if got, readErr := os.ReadFile(report); readErr != nil || string(got) != previousReport {
				t.Fatalf("previous rejected report was replaced: got=%q err=%v", got, readErr)
			}
			if got, readErr := os.ReadFile(external); readErr != nil || string(got) != sentinel {
				t.Fatalf("external target content changed: got=%q err=%v", got, readErr)
			}
			if info, statErr := os.Stat(external); statErr != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("external target permissions changed: info=%v err=%v", info, statErr)
			}
			matches, globErr := filepath.Glob(filepath.Join(dir, ".rejected.txt.tmp-*"))
			if globErr != nil || len(matches) != 0 {
				t.Fatalf("temporary rejected report was not cleaned: paths=%v err=%v", matches, globErr)
			}
		})
	}
}
