package fcdump

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func memStream(t *testing.T, name string, lines ...string) *stream {
	t.Helper()
	data := strings.Join(lines, "\n")
	if len(lines) > 0 {
		data += "\n"
	}
	s := newStream(name, io.NopCloser(strings.NewReader(data)))
	require.NoError(t, s.advance())
	return s
}

func u(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// fileParent is an fcapi_file export row for id n.
func fileParent(n int, sha1 string) string {
	return strings.Join([]string{u(n), "2025-01-01 00:00:00+00", "2025-01-01 00:00:00+00",
		`\N`, "test", `\N`, `\N`, "10", sha1, `\N`, `\N`, `\N`}, "\t")
}

func fileURL(file, rowID int, url string) string {
	return strings.Join([]string{u(file), fmt.Sprint(rowID), "web", url}, "\t")
}

func fileLink(file, rowID, release int) string {
	return strings.Join([]string{u(file), fmt.Sprint(rowID), u(release)}, "\t")
}

func runMerge(t *testing.T, fam string, parent *stream, kids ...*stream) ([]map[string]any, MergeStats, error) {
	t.Helper()
	var f family
	for _, x := range families {
		if x.name == fam {
			f = x
		}
	}
	opts := DefaultOptions()
	opts.Logger = log.New(io.Discard, "", 0)
	var buf bytes.Buffer
	var stats MergeStats
	err := merge(context.Background(), opts, f, parent, kids, json.NewEncoder(&buf), &stats)
	var out []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal(line, &m))
		out = append(out, m)
	}
	return out, stats, err
}

func TestMerge(t *testing.T) {
	parent := memStream(t, "files",
		fileParent(2, "first-copy"),
		fileParent(2, "second-copy"), // same row read at two ctids
		fileParent(5, "five"),
		fileParent(7, "seven"),
	)
	urls := memStream(t, "urls",
		fileURL(1, 100, "orphan before any parent"),
		fileURL(2, 11, "b"),
		fileURL(2, 10, "a"),
		fileURL(2, 11, "b"), // duplicate child row
		fileURL(3, 101, "orphan between parents (hidden file 3)"),
		fileURL(7, 12, "c"),
		fileURL(9, 102, "after the last parent"),
	)
	links := memStream(t, "links",
		fileLink(5, 1, 900),
		fileLink(5, 2, 800),
	)

	out, stats, err := runMerge(t, "file", parent, urls, links)
	require.NoError(t, err)
	require.Len(t, out, 3)

	assert.Equal(t, u(2), out[0]["id"])
	assert.Equal(t, "second-copy", out[0]["sha1"], "the last copy of a duplicated parent wins")
	assert.Equal(t, []any{
		map[string]any{"file_id": u(2), "rel": "web", "url": "a"},
		map[string]any{"file_id": u(2), "rel": "web", "url": "b"},
	}, out[0]["urls"], "children deduped and in row id order")
	assert.Equal(t, []any{}, out[0]["releases"])

	assert.Equal(t, []any{}, out[1]["urls"])
	assert.Equal(t, []any{map[string]any{"id": u(800)}, map[string]any{"id": u(900)}},
		out[1]["releases"], "release links sorted by release id")

	assert.Equal(t, u(7), out[2]["id"])
	assert.Len(t, out[2]["urls"], 1)

	assert.Equal(t, MergeStats{Entities: 3, DuplicateParents: 1, DuplicateChildren: 1,
		OrphanChildren: 2}, stats)
}

func TestMergeEmpty(t *testing.T) {
	out, stats, err := runMerge(t, "file", memStream(t, "files"), memStream(t, "urls",
		fileURL(1, 1, "orphan")), memStream(t, "links"))
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.Equal(t, int64(0), stats.Entities)
}

func TestMergeRejectsUnsortedInput(t *testing.T) {
	parent := memStream(t, "files", fileParent(5, "x"), fileParent(2, "y"))
	_, _, err := runMerge(t, "file", parent, memStream(t, "urls"), memStream(t, "links"))
	assert.ErrorContains(t, err, "is the file sorted?")
}

func TestMergeBadRow(t *testing.T) {
	parent := memStream(t, "files", u(1)+"\tnot-a-timestamp")
	_, _, err := runMerge(t, "file", parent, memStream(t, "urls"), memStream(t, "links"))
	assert.ErrorContains(t, err, u(1))
}

func TestDedup(t *testing.T) {
	var d dedup
	for i := range 100 {
		assert.False(t, d.seen(fmt.Sprint(i)))
	}
	for i := range 100 {
		assert.True(t, d.seen(fmt.Sprint(i)), "%d after switching to a map", i)
	}
}
