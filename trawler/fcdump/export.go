package fcdump

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"
)

// chunk is a ctid range of heap pages: [Start, End), or [Start, ∞) if End < 0.
type chunk struct {
	Index int   `json:"index"`
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

func (c chunk) file() string { return fmt.Sprintf("chunk-%05d.tsv.zst", c.Index) }

// chunkPlan is saved as plan.json in a table's work directory, so a resumed
// run exports exactly the chunks the first run planned.
type chunkPlan struct {
	Table      string    `json:"table"`
	Pages      int64     `json:"pages"`
	ChunkPages int64     `json:"chunk_pages"`
	MaxChunks  int       `json:"max_chunks"`
	Planned    time.Time `json:"planned"`
	Chunks     []chunk   `json:"chunks"`
}

func planChunks(pages, chunkPages int64, maxChunks int) []chunk {
	n := int((pages + chunkPages - 1) / chunkPages)
	if n < 1 {
		n = 1
	}
	truncated := maxChunks > 0 && maxChunks < n
	if truncated {
		n = maxChunks
	}
	out := make([]chunk, n)
	for i := range out {
		out[i] = chunk{Index: i, Start: int64(i) * chunkPages, End: int64(i+1) * chunkPages}
	}
	if !truncated {
		// The last chunk is open-ended so rows on pages added since the
		// table was measured are still exported.
		out[n-1].End = -1
	}
	return out
}

// loadOrPlan returns the saved plan for a table, or makes and saves one. A
// saved plan made with different chunking options is an error: mixing the
// two would export some pages twice and others not at all.
func loadOrPlan(ctx context.Context, db *pgxpool.Pool, opts Options, t table, dir string) (chunkPlan, error) {
	path := filepath.Join(dir, "plan.json")
	if bs, err := os.ReadFile(path); err == nil {
		var p chunkPlan
		if err := json.Unmarshal(bs, &p); err != nil {
			return p, fmt.Errorf("%s: %w", path, err)
		}
		if p.ChunkPages != opts.ChunkPages || p.MaxChunks != opts.MaxChunks {
			return p, fmt.Errorf("%s was made with --chunk-pages %d --max-chunks %d; "+
				"rerun with those or use a fresh --work-dir", path, p.ChunkPages, p.MaxChunks)
		}
		return p, nil
	} else if !os.IsNotExist(err) {
		return chunkPlan{}, err
	}

	var pages int64
	err := db.QueryRow(ctx,
		"SELECT pg_relation_size($1::regclass) / current_setting('block_size')::bigint",
		t.name).Scan(&pages)
	if err != nil {
		return chunkPlan{}, fmt.Errorf("size of %s: %w", t.name, err)
	}

	p := chunkPlan{
		Table:      t.name,
		Pages:      pages,
		ChunkPages: opts.ChunkPages,
		MaxChunks:  opts.MaxChunks,
		Planned:    time.Now().UTC(),
		Chunks:     planChunks(pages, opts.ChunkPages, opts.MaxChunks),
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return p, err
	}
	bs, _ := json.MarshalIndent(p, "", "  ")
	if err := writeFileAtomic(path, bs); err != nil {
		return p, err
	}
	return p, nil
}

// exportTable exports every chunk of t that isn't already on disk, up to
// opts.Parallel at a time. It returns the paths of all the plan's chunk files.
func exportTable(ctx context.Context, db *pgxpool.Pool, opts Options, t table, dir string, res *TableResult) ([]string, error) {
	plan, err := loadOrPlan(ctx, db, opts, t, dir)
	if err != nil {
		return nil, err
	}
	res.Chunks = len(plan.Chunks)

	paths := make([]string, len(plan.Chunks))
	var todo []chunk
	for i, c := range plan.Chunks {
		paths[i] = filepath.Join(dir, c.file())
		if _, err := os.Stat(paths[i]); err == nil {
			continue
		}
		todo = append(todo, c)
	}
	if len(todo) < len(plan.Chunks) {
		opts.Logger.Printf("fcdump: %s: %d of %d chunks already exported", t.name,
			len(plan.Chunks)-len(todo), len(plan.Chunks))
	}

	var (
		mu           sync.Mutex
		firstErr     error
		done         int
		bytes        int64
		started      = time.Now()
		lastLog      = time.Now()
		wg           sync.WaitGroup
		sem          = make(chan struct{}, max(opts.Parallel, 1))
		ctx2, cancel = context.WithCancel(ctx)
	)
	defer cancel()

	for _, c := range todo {
		sem <- struct{}{}
		if ctx2.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			n, err := withRetry(ctx2, opts, t.name, func() (int64, error) {
				return exportChunk(ctx2, db, opts, t, c, filepath.Join(dir, c.file()))
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("%s chunk %d: %w", t.name, c.Index, err)
					cancel()
				}
				return
			}
			done++
			bytes += n
			res.ChunksExported++
			if time.Since(lastLog) >= opts.ProgressEvery || done == len(todo) {
				secs := time.Since(started).Seconds()
				opts.Logger.Printf("fcdump: %s: exported %d/%d chunks, %.1f MB compressed, %.1f MB/s",
					t.name, done, len(todo), float64(bytes)/1e6, float64(bytes)/1e6/secs)
				lastLog = time.Now()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return paths, nil
}

// exportChunk COPYs one chunk into a zstd file, written as .tmp and renamed
// on success. It returns the compressed size.
func exportChunk(ctx context.Context, db *pgxpool.Pool, opts Options, t table, c chunk, path string) (int64, error) {
	conn, err := db.Acquire(ctx)
	if err != nil {
		return 0, fmt.Errorf("acquire: %w", err)
	}
	defer conn.Release()

	// The decoders depend on these output formats.
	if _, err := conn.Exec(ctx, "SET TimeZone = 'UTC'; SET DateStyle = 'ISO, YMD'"); err != nil {
		return 0, fmt.Errorf("set session formats: %w", err)
	}

	tmp := path + ".tmp"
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

	zw, err := zstd.NewWriter(f, intermediateZstd...)
	if err != nil {
		return 0, err
	}
	if _, err := conn.Conn().PgConn().CopyTo(ctx, zw, t.copySQL(c.Start, c.End)); err != nil {
		zw.Close()
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return 0, err
	}
	ok = true
	return st.Size(), nil
}

func withRetry[T any](ctx context.Context, opts Options, what string, f func() (T, error)) (T, error) {
	backoff := time.Second
	for attempt := 0; ; attempt++ {
		out, err := f()
		if err == nil {
			return out, nil
		}
		if ctx.Err() != nil || attempt >= opts.Retries {
			return out, err
		}
		opts.Logger.Printf("fcdump: %s: failed (attempt %d of %d), retrying in %s: %v",
			what, attempt+1, opts.Retries+1, backoff, err)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return out, errors.Join(err, ctx.Err())
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func writeFileAtomic(path string, bs []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, bs, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
