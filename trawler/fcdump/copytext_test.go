package fcdump

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitRow(t *testing.T) {
	cases := []struct {
		name string
		line string
		want []field
	}{
		{"plain", "a\tb\tc", []field{{val: "a"}, {val: "b"}, {val: "c"}}},
		{"null and empty differ", `\N` + "\t\t" + `x`,
			[]field{{null: true}, {val: ""}, {val: "x"}}},
		{"escaped framing characters", `tab\there` + "\t" + `nl\nhere` + "\t" + `cr\rhere`,
			[]field{{val: "tab\there"}, {val: "nl\nhere"}, {val: "cr\rhere"}}},
		{"backslash, and a literal \\N inside text", `a\\b` + "\t" + `\\N`,
			[]field{{val: `a\b`}, {val: `\N`}}},
		{"other escapes", `\b\f\v\x41\x4a\101\7z\q`,
			[]field{{val: "\b\f\vAJA\x07zq"}}},
		{"trailing lone backslash kept", `a\`, []field{{val: `a\`}}},
		{"utf-8 untouched", "é\t日本", []field{{val: "é"}, {val: "日本"}}},
		{"single empty field", "", []field{{val: ""}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, splitRow([]byte(c.line)))
		})
	}
}

func TestRowAccessors(t *testing.T) {
	r := &row{fields: splitRow([]byte(
		"2025-05-23 16:54:02.330123+00\t2022-01-30 18:21:22+00\t2020-02-29\t" +
			`\N` + "\t-5\t123456789012\t" + `{"a": [1, "x\\ty"]}` + "\t00000000-0000-4000-8000-000000000001"))}

	assert.Equal(t, time.Date(2025, 5, 23, 16, 54, 2, 330123000, time.UTC), time.Time(r.ts(0)))
	assert.Equal(t, "2022-01-30T18:21:22Z", r.ts(1).String())
	assert.Equal(t, "2020-02-29", time.Time(*r.datep(2)).Format(dateLayout))
	assert.Nil(t, r.strp(3))
	assert.Nil(t, r.int16p(3))
	assert.Nil(t, r.json(3))
	assert.Nil(t, r.uuidp(3))
	assert.Equal(t, int16(-5), r.int16(4))
	assert.Equal(t, int64(123456789012), *r.int64p(5))
	// COPY doubles the backslash of the JSON escape; decoding undoes that.
	assert.JSONEq(t, `{"a": [1, "x\ty"]}`, string(r.json(6)))
	assert.Equal(t, "00000000-0000-4000-8000-000000000001", r.uuid(7).String())
	require.NoError(t, r.err)

	r.str(3) // NULL where a value is required
	assert.ErrorContains(t, r.err, "column 3")

	bad := &row{fields: splitRow([]byte("nope"))}
	bad.uuid(0)
	assert.Error(t, bad.err)
	bad2 := &row{fields: splitRow([]byte("x"))}
	bad2.str(4)
	assert.ErrorContains(t, bad2.err, "only 1 columns")
}

func TestCopySQL(t *testing.T) {
	p := parentTable("fcapi_container", "name")
	assert.Equal(t,
		"COPY (SELECT id, created, updated, extra, source, hidden_reason, hidden_when, name"+
			" FROM fcapi_container WHERE ctid >= '(10,0)'::tid AND ctid < '(20,0)'::tid"+
			" AND hidden_when IS NULL) TO STDOUT",
		p.copySQL(10, 20))

	c := childTable("fcapi_fileurl", "file_id", "rel", "url")
	assert.Equal(t,
		"COPY (SELECT file_id, id, rel, url FROM fcapi_fileurl WHERE ctid >= '(20,0)'::tid) TO STDOUT",
		c.copySQL(20, -1))
}

func TestPlanChunks(t *testing.T) {
	assert.Equal(t, []chunk{{0, 0, 10}, {1, 10, 20}, {2, 20, -1}}, planChunks(25, 10, 0),
		"last chunk is open-ended")
	assert.Equal(t, []chunk{{0, 0, 10}, {1, 10, -1}}, planChunks(20, 10, 0))
	assert.Equal(t, []chunk{{0, 0, -1}}, planChunks(0, 10, 0), "empty table still gets a chunk")
	assert.Equal(t, []chunk{{0, 0, 10}, {1, 10, 20}}, planChunks(100, 10, 2),
		"truncated plans have no open-ended chunk")
	assert.Equal(t, []chunk{{0, 0, 10}, {1, 10, -1}}, planChunks(15, 10, 5),
		"max chunks above the real count changes nothing")
}

// Every family's builder must read exactly the columns its tables export;
// an off-by-one would decode the wrong column or none.
func TestFamilyColumnCounts(t *testing.T) {
	want := map[string][]int{
		"container":  {commonColCount + 7},
		"creator":    {commonColCount + 4},
		"webcapture": {commonColCount + 3, 4, 10},
		"file":       {commonColCount + 5, 4, 3},
		"release":    {commonColCount + 19, 4, 10, 6, 4},
	}
	for _, f := range families {
		got := []int{1 + len(f.parent.cols)}
		for _, c := range f.children {
			got = append(got, 1+len(c.cols))
		}
		assert.Equal(t, want[f.name], got, f.name)
	}
}
