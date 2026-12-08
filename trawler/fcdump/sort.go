package fcdump

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"

	"github.com/klauspost/compress/zstd"
)

// sortChunks sorts the rows of a table's chunk files by their first column
// (the key) into one zstd file at out. The work is done by GNU sort, which
// spills to tmpDir when the input outgrows --sort-mem; trawler decompresses
// into its stdin and compresses its stdout. It returns the number of rows.
//
// LC_ALL=C makes sort compare bytes, so lowercase UUID text sorts in the same
// order as the UUIDs themselves. Only the key is compared (-k1,1), and -s
// skips sort's whole-line tiebreak, which would be wasted work on rows that
// the merge reorders anyway.
func sortChunks(ctx context.Context, opts Options, chunks []string, out, tmpDir string) (int64, error) {
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return 0, err
	}

	args := []string{"-s", "-t", "\t", "-k1,1",
		"-S", opts.SortMem,
		"--parallel=" + strconv.Itoa(max(opts.SortParallel, 1)),
		"-T", tmpDir}
	if opts.SortBatchSize > 1 {
		args = append(args, "--batch-size="+strconv.Itoa(opts.SortBatchSize))
	}
	if opts.SortCompress != "" {
		args = append(args, "--compress-program="+opts.SortCompress)
	}
	cmd := exec.CommandContext(ctx, "sort", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}

	tmp := out + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()

	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start sort: %w", err)
	}

	// Feed sort from one goroutine while this one drains its output; sort
	// can't produce anything until its input is closed, but the pipes must
	// not deadlock either way.
	type feedResult struct {
		rows int64
		err  error
	}
	fed := make(chan feedResult, 1)
	go func() {
		rows, err := feedChunks(chunks, stdin)
		if cerr := stdin.Close(); err == nil {
			err = cerr
		}
		fed <- feedResult{rows, err}
	}()

	zw, err := zstd.NewWriter(f, intermediateZstd...)
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return 0, err
	}
	_, copyErr := io.Copy(zw, stdout)
	if copyErr != nil {
		// Nobody is reading sort's output any more, so it would block
		// forever and Wait with it.
		cmd.Process.Kill()
	}
	closeErr := zw.Close()
	waitErr := cmd.Wait()
	fr := <-fed

	if err := errors.Join(fr.err, copyErr, closeErr); err != nil {
		return 0, err
	}
	if waitErr != nil {
		return 0, fmt.Errorf("sort: %w: %s", waitErr, bytes.TrimSpace(stderr.Bytes()))
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, out); err != nil {
		return 0, err
	}
	ok = true
	return fr.rows, nil
}

// feedChunks decompresses each chunk file into w, counting rows.
func feedChunks(chunks []string, w io.Writer) (int64, error) {
	bw := bufio.NewWriterSize(w, 1<<20)
	cw := &lineCounter{w: bw}
	zr, err := zstd.NewReader(nil)
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	for _, path := range chunks {
		f, err := os.Open(path)
		if err != nil {
			return cw.lines, err
		}
		if err := zr.Reset(f); err != nil {
			f.Close()
			return cw.lines, err
		}
		_, err = io.Copy(cw, zr)
		f.Close()
		if err != nil {
			return cw.lines, fmt.Errorf("%s: %w", path, err)
		}
	}
	return cw.lines, bw.Flush()
}

type lineCounter struct {
	w     io.Writer
	lines int64
}

func (c *lineCounter) Write(p []byte) (int, error) {
	c.lines += int64(bytes.Count(p, []byte{'\n'}))
	return c.w.Write(p)
}
