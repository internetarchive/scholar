package fcdump

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"
)

// Options controls a dump. Start from DefaultOptions.
type Options struct {
	OutDir  string
	WorkDir string
	// Types to dump, by name (see TypeNames). Empty means all.
	Types []string
	// ChunkPages is how many heap pages each COPY reads.
	ChunkPages int64
	// MaxChunks exports only the first N chunks of each table, for
	// benchmarking. The output is then incomplete and marked partial.
	MaxChunks int
	// Parallel is how many chunks are exported at once, each on its own
	// connection.
	Parallel int
	// SortMem, SortParallel and SortCompress are passed to GNU sort as -S,
	// --parallel and --compress-program. An empty SortCompress leaves sort's
	// spill files uncompressed.
	SortMem      string
	SortParallel int
	SortCompress string
	// SortBatchSize is how many spilled runs GNU sort merges at once (its
	// --batch-size). Its default of 16 means several merge passes over the
	// release table, each rereading and rewriting all of it; with enough
	// runs merged at once it is a single pass.
	SortBatchSize int
	ZstdLevel     int
	// KeepWork keeps chunk and sorted files instead of deleting them as soon
	// as they have been used.
	KeepWork      bool
	Retries       int
	ProgressEvery time.Duration
	Version       string
	Logger        *log.Logger
}

func DefaultOptions() Options {
	return Options{
		ChunkPages:    131072, // 1 GiB of 8 KiB pages
		Parallel:      1,
		SortMem:       "1G",
		SortParallel:  2,
		SortCompress:  "zstd",
		SortBatchSize: 512,
		ZstdLevel:     3,
		Retries:       5,
		ProgressEvery: 30 * time.Second,
		Version:       "dev",
		Logger:        log.Default(),
	}
}

// intermediateZstd is used for chunk and sorted files. They are temporary and
// get decompressed again soon after, so encoder speed matters more than size:
// on a small VM, zstd at its default level was the biggest CPU cost of the
// export. --zstd-level applies to the final output only.
var intermediateZstd = []zstd.EOption{
	zstd.WithEncoderLevel(zstd.SpeedFastest),
	zstd.WithEncoderConcurrency(1),
}

// TableResult is one table's entry in the manifest.
type TableResult struct {
	Table string `json:"table"`
	// Reused means a sorted file from an earlier run was used as is.
	Reused         bool       `json:"reused,omitempty"`
	Chunks         int        `json:"chunks"`
	ChunksExported int        `json:"chunks_exported_this_run"`
	ExportStarted  *time.Time `json:"export_started,omitempty"`
	ExportFinished *time.Time `json:"export_finished,omitempty"`
	SortFinished   *time.Time `json:"sort_finished,omitempty"`
	Rows           int64      `json:"rows,omitempty"`
}

// TypeResult is one entity type's entry in the manifest.
type TypeResult struct {
	Type string `json:"type"`
	File string `json:"file"`
	// Skipped means the output file already existed and was left alone.
	Skipped  bool          `json:"skipped,omitempty"`
	Started  time.Time     `json:"started"`
	Finished *time.Time    `json:"finished"`
	Tables   []TableResult `json:"tables,omitempty"`
	Merge    MergeStats    `json:"merge"`
	Error    string        `json:"error,omitempty"`
}

// Manifest is written to manifest.json alongside the dump files.
type Manifest struct {
	Version  string       `json:"trawler_version"`
	Started  time.Time    `json:"started"`
	Finished time.Time    `json:"finished"`
	Partial  bool         `json:"partial"`
	Note     string       `json:"note"`
	Types    []TypeResult `json:"types"`
}

const manifestNote = "Best-effort dump: tables are read in chunks at different " +
	"times, so the dump is not a single point in time. Hidden entities are " +
	"excluded; ids referring to other entities may name hidden or missing ones. " +
	"File lines list their releases as ids only."

// CheckTools reports whether the external programs a dump needs are on PATH.
func CheckTools(opts Options) error {
	need := []string{"sort"}
	if opts.SortCompress != "" {
		need = append(need, opts.SortCompress)
	}
	for _, t := range need {
		if _, err := exec.LookPath(t); err != nil {
			return fmt.Errorf("%s not found on PATH: %w", t, err)
		}
	}
	return nil
}

// Dump writes one zstd-compressed NDJSON file per selected type into
// opts.OutDir, plus manifest.json, using opts.WorkDir for intermediate files.
// A type that fails leaves its work files behind (a rerun resumes from them)
// and does not stop the others; Dump then returns an error naming the failed
// types.
func Dump(ctx context.Context, db *pgxpool.Pool, opts Options) error {
	selected, err := selectFamilies(opts.Types)
	if err != nil {
		return err
	}
	if opts.ChunkPages < 1 {
		return fmt.Errorf("chunk pages must be positive")
	}
	if err := CheckTools(opts); err != nil {
		return err
	}
	for _, d := range []string{opts.OutDir, opts.WorkDir} {
		if d == "" {
			return fmt.Errorf("out and work directories are required")
		}
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	m := Manifest{Version: opts.Version, Started: time.Now().UTC(), Note: manifestNote,
		Partial: opts.MaxChunks > 0}
	for _, fam := range selected {
		if ctx.Err() != nil {
			break
		}
		m.Types = append(m.Types, dumpFamily(ctx, db, opts, fam))
	}
	m.Finished = time.Now().UTC()

	bs, _ := json.MarshalIndent(m, "", "  ")
	if err := writeFileAtomic(filepath.Join(opts.OutDir, "manifest.json"), append(bs, '\n')); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	var failed []string
	for _, r := range m.Types {
		if r.Error != "" {
			failed = append(failed, r.Type)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("dump failed for: %s", strings.Join(failed, ", "))
	}
	return nil
}

func selectFamilies(names []string) ([]family, error) {
	if len(names) == 0 {
		return families, nil
	}
	want := map[string]bool{}
	for _, n := range names {
		want[strings.TrimSpace(n)] = true
	}
	var out []family
	for _, f := range families {
		if want[f.name] {
			out = append(out, f)
			delete(want, f.name)
		}
	}
	if len(want) > 0 {
		var bad []string
		for n := range want {
			bad = append(bad, n)
		}
		return nil, fmt.Errorf("unknown type(s) %v; valid types: %v", bad, TypeNames())
	}
	return out, nil
}

func dumpFamily(ctx context.Context, db *pgxpool.Pool, opts Options, fam family) TypeResult {
	res := TypeResult{Type: fam.name, File: fam.outFile, Started: time.Now().UTC()}
	out := filepath.Join(opts.OutDir, fam.outFile)
	if _, err := os.Stat(out); err == nil {
		opts.Logger.Printf("fcdump: %s: %s already exists; skipping", fam.name, out)
		res.Skipped = true
		return res
	}

	err := func() error {
		famDir := filepath.Join(opts.WorkDir, fam.name)
		sorted, err := exportAndSort(ctx, db, opts, fam, famDir, &res)
		if err != nil {
			return err
		}
		if err := mergeFamily(ctx, opts, fam, sorted, out, &res.Merge); err != nil {
			return fmt.Errorf("merge: %w", err)
		}
		if !opts.KeepWork {
			if err := os.RemoveAll(famDir); err != nil {
				opts.Logger.Printf("fcdump: %s: could not remove %s: %v", fam.name, famDir, err)
			}
		}
		return nil
	}()

	if err != nil {
		res.Error = err.Error()
		opts.Logger.Printf("fcdump: %s: FAILED: %v (work files kept in %s; rerun to resume)",
			fam.name, err, filepath.Join(opts.WorkDir, fam.name))
		return res
	}
	fin := time.Now().UTC()
	res.Finished = &fin
	opts.Logger.Printf("fcdump: %s: done, %d entities in %s", fam.name, res.Merge.Entities,
		fin.Sub(res.Started).Round(time.Second))
	return res
}

// exportAndSort exports each of the family's tables in turn, parent first,
// and sorts each one as soon as its export is done. Sorting is local work and
// exporting is replica work, so the sort of one table overlaps the export of
// the next. Sorts run one at a time to keep --sort-mem a real bound. It
// returns the sorted files: parent, then children in order.
func exportAndSort(ctx context.Context, db *pgxpool.Pool, opts Options, fam family, famDir string, res *TypeResult) ([]string, error) {
	tables := append([]table{fam.parent}, fam.children...)
	res.Tables = make([]TableResult, len(tables))

	// A failed sort stops the exports too: there is no point reading the
	// rest of the family from the replica.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sorted := make([]string, len(tables))

	type sortJob struct {
		i      int
		chunks []string
		dir    string
	}
	jobs := make(chan sortJob, len(tables))
	var sortErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := range jobs {
			if sortErr != nil {
				continue
			}
			t := tables[j.i]
			opts.Logger.Printf("fcdump: %s: sorting %d chunks", t.name, len(j.chunks))
			start := time.Now()
			rows, err := sortChunks(ctx, opts, j.chunks, sorted[j.i], filepath.Join(opts.WorkDir, "tmp"))
			if err != nil {
				sortErr = fmt.Errorf("sort %s: %w", t.name, err)
				cancel()
				continue
			}
			fin := time.Now().UTC()
			res.Tables[j.i].SortFinished = &fin
			res.Tables[j.i].Rows = rows
			opts.Logger.Printf("fcdump: %s: sorted %d rows in %s", t.name, rows,
				time.Since(start).Round(time.Second))
			if !opts.KeepWork {
				for _, c := range j.chunks {
					os.Remove(c)
				}
			}
		}
	}()

	var exportErr error
	for i, t := range tables {
		tr := &res.Tables[i]
		tr.Table = t.name
		dir := filepath.Join(famDir, t.name)
		sorted[i] = filepath.Join(famDir, t.name+".sorted.tsv.zst")

		// Check the plan even when the sorted file exists, so a work dir from
		// a run with other chunking options is never silently reused.
		if _, err := os.Stat(filepath.Join(dir, "plan.json")); err == nil {
			if _, err := loadOrPlan(ctx, db, opts, t, dir); err != nil {
				exportErr = err
				break
			}
		}
		if _, err := os.Stat(sorted[i]); err == nil {
			tr.Reused = true
			opts.Logger.Printf("fcdump: %s: reusing %s", t.name, sorted[i])
			continue
		}

		start := time.Now().UTC()
		tr.ExportStarted = &start
		chunks, err := exportTable(ctx, db, opts, t, dir, tr)
		if err != nil {
			exportErr = fmt.Errorf("export %s: %w", t.name, err)
			break
		}
		fin := time.Now().UTC()
		tr.ExportFinished = &fin
		jobs <- sortJob{i: i, chunks: chunks, dir: dir}
	}
	close(jobs)
	wg.Wait()

	// A sort failure cancels the exports, so report it ahead of the export
	// error it caused.
	if sortErr != nil {
		return nil, sortErr
	}
	if exportErr != nil {
		return nil, exportErr
	}
	return sorted, nil
}

// mergeFamily merges the sorted files into the family's NDJSON output,
// written as .tmp and renamed when complete.
func mergeFamily(ctx context.Context, opts Options, fam family, sorted []string, out string, stats *MergeStats) error {
	var streams []*stream
	defer func() {
		for _, s := range streams {
			s.Close()
		}
	}()
	for _, path := range sorted {
		s, err := openStream(path)
		if err != nil {
			return err
		}
		streams = append(streams, s)
	}

	tmp := out + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer f.Close()
	bw := bufio.NewWriterSize(f, 1<<20)
	zw, err := zstd.NewWriter(bw, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(opts.ZstdLevel)))
	if err != nil {
		return err
	}
	enc := json.NewEncoder(zw)
	// Go would otherwise write <, > and & as < etc. Both decode the
	// same, but unescaped is easier to read and matches the API more closely.
	enc.SetEscapeHTML(false)

	if err := merge(ctx, opts, fam, streams[0], streams[1:], enc, stats); err != nil {
		zw.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}
