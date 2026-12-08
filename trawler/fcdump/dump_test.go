package fcdump

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The DB tests need a disposable Postgres. `make test-db` starts one in
// podman and sets FCDUMP_TEST_DSN. Everything is created inside a fresh
// schema that is dropped afterwards, so the target database is not touched
// otherwise.

func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("DB test skipped under -short")
	}
	dsn := os.Getenv("FCDUMP_TEST_DSN")
	if dsn == "" {
		t.Skip("FCDUMP_TEST_DSN not set; run `make test-db`")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("fcdump_test_%d", rand.Uint32())

	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(db.Close)

	ddl, err := os.ReadFile(filepath.Join("testdata", "schema.sql"))
	require.NoError(t, err)
	_, err = db.Exec(ctx, string(ddl))
	require.NoError(t, err)
	return db
}

// ids are chosen so their sort order is obvious: idN sorts before idN+1.
func id(n int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", n))
}

func seed(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	stmts := []string{
		// containers: one visible, one hidden
		`INSERT INTO fcapi_container (id, created, updated, source, name, extra)
		 VALUES ('` + id(1).String() + `', '2025-05-23 16:54:02.330123+00', '2026-01-01 00:00:00+00',
		         'test', 'Visible Journal', '{"b": 1, "a": [1, 2]}')`,
		`INSERT INTO fcapi_container (id, source, name, hidden_when, hidden_reason)
		 VALUES ('` + id(2).String() + `', 'test', 'Hidden Journal', now(), 'takedown')`,

		`INSERT INTO fcapi_creator (id, source, display_name, orcid)
		 VALUES ('` + id(10).String() + `', 'test', 'A. Person', '0000-0001-2345-6789')`,

		// release 20: visible, with children inserted out of display order
		`INSERT INTO fcapi_release (id, source, title, work_id, container_id, release_date,
		                            release_year, refs, legacy_doi)
		 VALUES ('` + id(20).String() + `', 'test', 'Full Release', '` + id(900).String() + `',
		         '` + id(2).String() + `', '2020-02-29', 2020, '[{"key": "r1"}]', 'ignored')`,
		`INSERT INTO fcapi_releaseextid (release_id, id_type, id_value) VALUES
		 ('` + id(20).String() + `', 'pmid', '123'),
		 ('` + id(20).String() + `', 'doi', '10.123/abc')`,
		`INSERT INTO fcapi_releasecontrib (release_id, raw_name, position, creator_id, extra) VALUES
		 ('` + id(20).String() + `', 'second', 1, NULL, NULL),
		 ('` + id(20).String() + `', 'unpositioned', NULL, NULL, '{"x": true}'),
		 ('` + id(20).String() + `', 'first', 0, '` + id(10).String() + `', NULL)`,
		`INSERT INTO fcapi_releaseabstract (release_id, sha1, content, mimetype) VALUES
		 ('` + id(20).String() + `', 'deadbeef',
		  E'An <abstract> & more\twith a tab\nand a newline, a \\ backslash, \\N, and é', 'text/plain')`,
		`INSERT INTO fcapi_releaseref (release_id, target_release_id, position) VALUES
		 ('` + id(20).String() + `', '` + id(22).String() + `', 1),
		 ('` + id(20).String() + `', '` + id(21).String() + `', 0)`,

		// release 21: hidden. 22-1021: visible, no children, with long titles
		// so the release table spans dozens of heap pages (and so dozens of
		// chunks at --chunk-pages 1).
		`INSERT INTO fcapi_release (id, source, title, work_id, hidden_when)
		 VALUES ('` + id(21).String() + `', 'test', 'Hidden Release', '` + id(901).String() + `', now())`,
		`INSERT INTO fcapi_release (id, source, title, work_id)
		 SELECT ('00000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid, 'test',
		        'Bare Release ' || n || ' ' || repeat('x', 300), '` + id(902).String() + `'
		 FROM generate_series(22, 1021) n`,

		// file 30: visible, linked to a visible and a hidden release. 31: hidden.
		`INSERT INTO fcapi_file (id, source, size_bytes, sha1, mimetype)
		 VALUES ('` + id(30).String() + `', 'test', 1234, 'abc', 'application/pdf')`,
		`INSERT INTO fcapi_fileurl (file_id, rel, url) VALUES
		 ('` + id(30).String() + `', 'web', 'https://example.com/a.pdf'),
		 ('` + id(30).String() + `', 'webarchive', 'https://web.archive.org/web/1/https://example.com/a.pdf')`,
		`INSERT INTO fcapi_releasefile (file_id, release_id) VALUES
		 ('` + id(30).String() + `', '` + id(21).String() + `'),
		 ('` + id(30).String() + `', '` + id(20).String() + `')`,
		`INSERT INTO fcapi_file (id, source, hidden_when)
		 VALUES ('` + id(31).String() + `', 'test', now())`,

		// webcapture 40 with a url and two cdx lines
		`INSERT INTO fcapi_webcapture (id, source, release_id, original_url, captured)
		 VALUES ('` + id(40).String() + `', 'test', '` + id(20).String() + `',
		         'https://example.com/', '2022-01-30 18:21:22+00')`,
		`INSERT INTO fcapi_webcaptureurl (webcapture_id, rel, url) VALUES
		 ('` + id(40).String() + `', 'wayback', 'https://web.archive.org/web/20220130182122/https://example.com/')`,
		`INSERT INTO fcapi_webcapturecdx (webcapture_id, surt, captured, url, mimetype,
		                                  status_code, sha1, sha256, size_bytes) VALUES
		 ('` + id(40).String() + `', 'com,example)/', '2022-01-30 18:21:22+00',
		  'https://example.com/', 'text/html', 200, 'aa', 'bb', 10),
		 ('` + id(40).String() + `', 'com,example)/x.css', '2022-01-30 18:21:23.5+00',
		  'https://example.com/x.css', 'text/css', NULL, 'cc', 'dd', NULL)`,
	}
	for _, s := range stmts {
		_, err := db.Exec(context.Background(), s)
		require.NoError(t, err, s)
	}
}

func testOptions(t *testing.T) Options {
	opts := DefaultOptions()
	opts.OutDir = t.TempDir()
	opts.WorkDir = t.TempDir()
	opts.ChunkPages = 1 // tiny tables still span many chunks
	opts.SortMem = "16M"
	opts.Retries = 0
	opts.Logger = log.New(io.Discard, "", 0)
	return opts
}

// readLines decodes every line of a dump file into a generic map.
func readLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	zr, err := zstd.NewReader(f)
	require.NoError(t, err)
	defer zr.Close()

	var out []map[string]any
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		var m map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &m), sc.Text())
		out = append(out, m)
	}
	require.NoError(t, sc.Err())
	return out
}

func ids(lines []map[string]any) []string {
	var out []string
	for _, l := range lines {
		out = append(out, l["id"].(string))
	}
	return out
}

func TestDumpDB(t *testing.T) {
	db := testDB(t)
	seed(t, db)
	opts := testOptions(t)
	opts.Parallel = 3 // exercise concurrent chunk exports
	dir := opts.OutDir
	require.NoError(t, Dump(context.Background(), db, opts))

	t.Run("containers", func(t *testing.T) {
		lines := readLines(t, filepath.Join(dir, "containers.ndjson.zst"))
		require.Equal(t, []string{id(1).String()}, ids(lines))
		c := lines[0]
		assert.Equal(t, "2025-05-23T16:54:02.330Z", c["created"])
		assert.Equal(t, "2026-01-01T00:00:00Z", c["updated"])
		assert.Equal(t, map[string]any{"a": []any{1.0, 2.0}, "b": 1.0}, c["extra"])
		assert.Nil(t, c["hidden_when"])
		assert.Nil(t, c["wikidata_qid"])
	})

	t.Run("creators", func(t *testing.T) {
		lines := readLines(t, filepath.Join(dir, "creators.ndjson.zst"))
		require.Equal(t, []string{id(10).String()}, ids(lines))
		assert.Equal(t, "0000-0001-2345-6789", lines[0]["orcid"])
	})

	t.Run("releases", func(t *testing.T) {
		lines := readLines(t, filepath.Join(dir, "releases.ndjson.zst"))
		// 21 is hidden; 20 and 22-1021 are spread over many chunks, and each
		// must come out exactly once, in id order.
		want := []string{id(20).String()}
		for n := 22; n <= 1021; n++ {
			want = append(want, id(n).String())
		}
		require.Equal(t, want, ids(lines))

		r := lines[0]
		// container 2 is hidden, but the reference is kept.
		assert.Equal(t, id(2).String(), r["container_id"])
		assert.Equal(t, "2020-02-29", r["release_date"])
		assert.Equal(t, 2020.0, r["release_year"])
		assert.Equal(t, []any{map[string]any{"key": "r1"}}, r["refs"])
		assert.NotContains(t, r, "legacy_doi")
		assert.NotContains(t, r, "legacy_rev")

		var names []any
		for _, c := range r["contribs"].([]any) {
			names = append(names, c.(map[string]any)["raw_name"])
		}
		assert.Equal(t, []any{"first", "second", "unpositioned"}, names)
		first := r["contribs"].([]any)[0].(map[string]any)
		assert.Equal(t, id(10).String(), first["creator_id"])
		assert.Equal(t, id(20).String(), first["release_id"])
		assert.Nil(t, first["extra"])

		var extids []any
		for _, e := range r["extids"].([]any) {
			extids = append(extids, e.(map[string]any)["id_type"])
		}
		assert.Equal(t, []any{"pmid", "doi"}, extids, "extids keep insertion (row id) order")

		var targets []any
		for _, c := range r["citations"].([]any) {
			targets = append(targets, c.(map[string]any)["target_release_id"])
		}
		assert.Equal(t, []any{id(21).String(), id(22).String()}, targets)

		assert.Equal(t, "An <abstract> & more\twith a tab\nand a newline, a \\ backslash, \\N, and é",
			r["abstracts"].([]any)[0].(map[string]any)["content"], "COPY escapes round-trip")

		bare := lines[1]
		for _, k := range []string{"extids", "contribs", "abstracts", "citations"} {
			assert.Equal(t, []any{}, bare[k], k)
		}
		assert.Nil(t, bare["refs"])
		assert.Nil(t, bare["container_id"])
	})

	t.Run("files", func(t *testing.T) {
		lines := readLines(t, filepath.Join(dir, "files.ndjson.zst"))
		require.Equal(t, []string{id(30).String()}, ids(lines))
		f := lines[0]
		assert.Equal(t, []any{
			map[string]any{"id": id(20).String()},
			map[string]any{"id": id(21).String()}, // hidden, but kept
		}, f["releases"])
		assert.Len(t, f["urls"], 2)
		assert.Equal(t, "web", f["urls"].([]any)[0].(map[string]any)["rel"])
		assert.Equal(t, 1234.0, f["size_bytes"])
		assert.Nil(t, f["md5"])
	})

	t.Run("webcaptures", func(t *testing.T) {
		lines := readLines(t, filepath.Join(dir, "webcaptures.ndjson.zst"))
		require.Equal(t, []string{id(40).String()}, ids(lines))
		w := lines[0]
		assert.Equal(t, "2022-01-30T18:21:22Z", w["captured"])
		cdx := w["cdx_lines"].([]any)
		require.Len(t, cdx, 2)
		assert.Equal(t, "2022-01-30T18:21:23.500Z", cdx[1].(map[string]any)["captured"])
		assert.Nil(t, cdx[1].(map[string]any)["status_code"])
		assert.Equal(t, 200.0, cdx[0].(map[string]any)["status_code"])
	})

	t.Run("manifest", func(t *testing.T) {
		bs, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		require.NoError(t, err)
		var m Manifest
		require.NoError(t, json.Unmarshal(bs, &m))
		assert.False(t, m.Partial)
		rows := map[string]int64{}
		for _, r := range m.Types {
			assert.Empty(t, r.Error)
			assert.NotNil(t, r.Finished)
			rows[r.Type] = r.Merge.Entities
		}
		assert.Equal(t, map[string]int64{"container": 1, "creator": 1, "webcapture": 1,
			"file": 1, "release": 1001}, rows)

		tmps, _ := filepath.Glob(filepath.Join(dir, "*.tmp"))
		assert.Empty(t, tmps)
		for _, f := range families {
			_, err := os.Stat(filepath.Join(opts.WorkDir, f.name))
			assert.True(t, os.IsNotExist(err), "%s work files removed", f.name)
		}
	})
}

func readManifest(t *testing.T, dir string) Manifest {
	t.Helper()
	bs, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	require.NoError(t, err)
	var m Manifest
	require.NoError(t, json.Unmarshal(bs, &m))
	return m
}

func TestDumpDBResume(t *testing.T) {
	db := testDB(t)
	seed(t, db)

	opts := testOptions(t)
	opts.Types = []string{"release"}
	opts.KeepWork = true
	require.NoError(t, Dump(context.Background(), db, opts))
	out := filepath.Join(opts.OutDir, "releases.ndjson.zst")
	first := readLines(t, out)

	// Simulate an interrupted run: one parent chunk never finished, so the
	// parent table was never sorted and nothing was merged.
	famDir := filepath.Join(opts.WorkDir, "release")
	chunks, _ := filepath.Glob(filepath.Join(famDir, "fcapi_release", "chunk-*.tsv.zst"))
	require.Greater(t, len(chunks), 5, "release table should span several chunks")
	require.NoError(t, os.Remove(chunks[3]))
	require.NoError(t, os.Remove(filepath.Join(famDir, "fcapi_release.sorted.tsv.zst")))
	require.NoError(t, os.Remove(out))

	require.NoError(t, Dump(context.Background(), db, opts))
	assert.Equal(t, first, readLines(t, out))

	m := readManifest(t, opts.OutDir)
	tables := m.Types[0].Tables
	assert.Equal(t, "fcapi_release", tables[0].Table)
	assert.Equal(t, 1, tables[0].ChunksExported, "only the missing chunk is re-exported")
	for _, tr := range tables[1:] {
		assert.True(t, tr.Reused, "%s sorted file reused", tr.Table)
	}
}

func TestDumpDBMaxChunks(t *testing.T) {
	db := testDB(t)
	seed(t, db)

	opts := testOptions(t)
	opts.Types = []string{"release"}
	opts.MaxChunks = 2
	opts.KeepWork = true
	require.NoError(t, Dump(context.Background(), db, opts))

	m := readManifest(t, opts.OutDir)
	assert.True(t, m.Partial)
	assert.Equal(t, 2, m.Types[0].Tables[0].Chunks)
	n := m.Types[0].Merge.Entities
	assert.Greater(t, n, int64(0))
	assert.Less(t, n, int64(1001))

	// The work dir now holds a truncated plan; a full run must not reuse it.
	require.NoError(t, os.Remove(filepath.Join(opts.OutDir, "releases.ndjson.zst")))
	opts.MaxChunks = 0
	err := Dump(context.Background(), db, opts)
	require.Error(t, err)
	m = readManifest(t, opts.OutDir)
	assert.Contains(t, m.Types[0].Error, "fresh --work-dir")
}

func TestSelectFamilies(t *testing.T) {
	_, err := selectFamilies([]string{"release", "work"})
	assert.ErrorContains(t, err, "work")

	fams, err := selectFamilies([]string{"release", "container"})
	require.NoError(t, err)
	// dump order, not argument order
	assert.Equal(t, "container", fams[0].name)
	assert.Equal(t, "release", fams[1].name)
}
