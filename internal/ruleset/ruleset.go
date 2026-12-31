package ruleset

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"filtrite/internal/pathutil"
)

type Options struct {
	Converter string
	Input     string
	Output    string
	Log       string
}

type namedPath struct {
	name string
	path string
}

func rejectAliasedPaths(input, output, converter, logPath string) error {
	paths := []namedPath{
		{name: "input", path: input},
		{name: "output", path: output},
		{name: "converter", path: converter},
	}
	if logPath != "" {
		paths = append(paths, namedPath{name: "log", path: logPath})
	}

	for i := range paths {
		resolvedPath, err := pathutil.Resolve(paths[i].path)
		if err != nil {
			return fmt.Errorf("resolve %s path %q: %w", paths[i].name, paths[i].path, err)
		}
		paths[i].path = resolvedPath
	}

	// Stat each canonical path exactly once; the pairwise loop below only
	// reads the cached results.
	infos := make([]os.FileInfo, len(paths))
	statErrs := make([]error, len(paths))
	for i := range paths {
		infos[i], statErrs[i] = os.Stat(paths[i].path)
	}
	if statErrs[0] != nil {
		return fmt.Errorf("input: %w", statErrs[0])
	}
	if !infos[0].Mode().IsRegular() {
		return fmt.Errorf("input is not a regular file: %s", input)
	}

	for i := 0; i < len(paths); i++ {
		if statErrs[i] != nil && !os.IsNotExist(statErrs[i]) {
			return fmt.Errorf("stat %s path %q: %w", paths[i].name, paths[i].path, statErrs[i])
		}
		for j := i + 1; j < len(paths); j++ {
			if paths[i].path == paths[j].path {
				return fmt.Errorf("%s and %s paths must not alias: %q", paths[i].name, paths[j].name, paths[i].path)
			}
			if statErrs[i] == nil && statErrs[j] == nil && os.SameFile(infos[i], infos[j]) {
				return fmt.Errorf("%s and %s paths must not alias: %q and %q refer to the same file", paths[i].name, paths[j].name, paths[i].path, paths[j].path)
			}
		}
	}
	return nil
}

// checkLeafPath validates the final component of an output or log path before
// any temporary file is created. A missing leaf is acceptable. A symlink is
// rejected rather than followed, and any other non-regular object is rejected
// so the atomic replacement cannot clobber a directory, FIFO, or device.
func checkLeafPath(label, path string) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s path must not be a symlink: %s", label, path)
	case err == nil && !info.Mode().IsRegular():
		return fmt.Errorf("%s path must be a regular file: %s", label, path)
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("inspect %s path: %w", label, err)
	}
	return nil
}

func Convert(ctx context.Context, o Options) error {
	if strings.TrimSpace(o.Converter) == "" {
		return fmt.Errorf("converter is empty")
	}
	if strings.TrimSpace(o.Input) == "" {
		return fmt.Errorf("input is empty")
	}
	if strings.TrimSpace(o.Output) == "" {
		return fmt.Errorf("output is empty")
	}
	if o.Log != "" && strings.TrimSpace(o.Log) == "" {
		return fmt.Errorf("log path must be empty or a non-blank path")
	}
	// An already-canceled operation must not truncate an existing converter
	// log or create output directories/temp files merely to fail at cmd.Run.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("converter canceled: %w", err)
	}
	// Resolve PATH lookup before touching the log or output. Besides making
	// missing converters fail without side effects, protecting this actual
	// executable path prevents a log/output argument from truncating or
	// replacing the converter binary itself.
	converterPath, err := exec.LookPath(o.Converter)
	if err != nil {
		return fmt.Errorf("find converter %q: %w", o.Converter, err)
	}
	if err := rejectAliasedPaths(o.Input, o.Output, converterPath, o.Log); err != nil {
		return err
	}
	// The output is atomically replaced after conversion. Reject leaf symlinks
	// rather than silently replacing a link whose target may be outside the
	// build tree, and reject other non-regular objects before creating temps.
	if err := checkLeafPath("output", o.Output); err != nil {
		return err
	}
	if o.Log != "" {
		if err := checkLeafPath("log", o.Log); err != nil {
			return err
		}
	}
	outDir := filepath.Dir(o.Output) // never empty: "." for a bare filename
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	tmp, err := os.CreateTemp(outDir, "."+filepath.Base(o.Output)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	tmpInfo, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("inspect temporary output: %w", err)
	}
	// Keep the original descriptor open until publication. The converter writes
	// through the pathname, while descriptor-based chmod below ensures a path
	// swap cannot redirect permission changes to an unrelated target.
	tmpClosed := false
	// The temporary output is removed on every failure path. After a successful
	// rename it no longer exists under tmpPath, so the cleanup is skipped rather
	// than issuing a second removal against a path that was already published.
	tmpPublished := false
	defer func() {
		if !tmpClosed {
			_ = tmp.Close()
		}
		if !tmpPublished {
			_ = os.Remove(tmpPath)
		}
	}()
	args := []string{"--input_format=filter-list", "--output_format=unindexed-ruleset", "--input_files=" + o.Input, "--output_file=" + tmpPath}
	cmd := exec.CommandContext(ctx, converterPath, args...)
	var logf *os.File
	var logTempPath string
	var logTempInfo os.FileInfo
	logPublished := false
	if o.Log != "" {
		if err := os.MkdirAll(filepath.Dir(o.Log), 0o755); err != nil {
			return fmt.Errorf("create log directory: %w", err)
		}
		// Write the log to a same-directory temporary file and replace the
		// requested path only after the process exits. os.Create(o.Log) would
		// truncate any unrelated file hard-linked to an existing log path.
		logf, err = os.CreateTemp(filepath.Dir(o.Log), "."+filepath.Base(o.Log)+".tmp-*")
		if err != nil {
			return fmt.Errorf("create converter log: %w", err)
		}
		logTempPath = logf.Name()
		logTempInfo, err = logf.Stat()
		if err != nil {
			_ = logf.Close()
			_ = os.Remove(logTempPath)
			return fmt.Errorf("inspect temporary converter log: %w", err)
		}
		defer func() {
			if !logPublished {
				_ = os.Remove(logTempPath)
			}
		}()
		cmd.Stdout = logf
		cmd.Stderr = logf
	}
	runErr := cmd.Run()
	var logErr error
	if logf != nil {
		if err := logf.Chmod(0o644); err != nil {
			logErr = errors.Join(logErr, fmt.Errorf("set converter log permissions: %w", err))
		}
		if err := logf.Close(); err != nil {
			logErr = errors.Join(logErr, fmt.Errorf("close converter log: %w", err))
		}
		// Publish only a completely finalized log. If chmod or close failed,
		// keep the previous log intact and let the deferred cleanup remove the
		// temporary file.
		if logErr == nil {
			// The converter inherits the temporary log as stdout/stderr and can
			// discover its path through /proc/self/fd/1 on Linux. Verify that the
			// directory entry still names the original regular file before
			// publishing it; otherwise a child could replace it with a symlink or
			// hard link and make the wrapper publish an unrelated path/inode.
			info, err := os.Lstat(logTempPath)
			switch {
			case err != nil:
				logErr = fmt.Errorf("converter replaced its temporary log file: %w", err)
			case !info.Mode().IsRegular():
				logErr = fmt.Errorf("converter replaced its temporary log file with a non-regular object")
			case !os.SameFile(logTempInfo, info):
				logErr = fmt.Errorf("converter replaced its temporary log file")
			default:
				if err := os.Rename(logTempPath, o.Log); err != nil {
					logErr = fmt.Errorf("replace converter log %s: %w", o.Log, err)
				} else {
					logPublished = true
				}
			}
		}
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("converter canceled: %w", errors.Join(ctx.Err(), logErr))
		}
		if o.Log != "" {
			if logErr == nil {
				return fmt.Errorf("converter failed (see %s): %w", o.Log, runErr)
			}
			return fmt.Errorf("converter failed and converter log could not be saved: %w", errors.Join(runErr, logErr))
		}
		return fmt.Errorf("converter failed: %w", runErr)
	}
	if logErr != nil {
		return fmt.Errorf("save converter log: %w", logErr)
	}
	info, err := os.Lstat(tmpPath)
	if err != nil {
		return fmt.Errorf("converter did not create output: %w", err)
	}
	// The converter is an external process and can replace the temporary
	// output path itself. Do not follow a symlink (or chmod a special file's
	// target) when validating and publishing its result.
	if !info.Mode().IsRegular() {
		return fmt.Errorf("converter output is not a regular file")
	}
	// A regular-file check alone does not detect replacement with a hard link
	// to an unrelated file. Compare the directory entry with the inode created
	// above before chmod or publication, so a converter cannot change the mode
	// of an external hard-link target.
	if !os.SameFile(tmpInfo, info) {
		return fmt.Errorf("converter replaced its temporary output file")
	}
	if info.Size() == 0 {
		return fmt.Errorf("converter created empty output")
	}
	// CreateTemp uses 0600; published artifacts should be world-readable.
	// Chmod the original descriptor, not the path that an external converter
	// may have replaced after the identity check above.
	if err := tmp.Chmod(0o644); err != nil {
		return fmt.Errorf("set output permissions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync converter output: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close converter output: %w", err)
	}
	tmpClosed = true
	// Recheck after closing: the first identity check protects descriptor
	// chmod, while this one ensures only the original file is renamed.
	info, err = os.Lstat(tmpPath)
	switch {
	case err != nil:
		return fmt.Errorf("inspect temporary converter output before publication: %w", err)
	case !info.Mode().IsRegular():
		return fmt.Errorf("converter output is not a regular file")
	case !os.SameFile(tmpInfo, info):
		return fmt.Errorf("converter replaced its temporary output file")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("converter canceled before publication: %w", err)
	}
	if err := os.Rename(tmpPath, o.Output); err != nil {
		return fmt.Errorf("replace output %s: %w", o.Output, err)
	}
	tmpPublished = true
	return nil
}
