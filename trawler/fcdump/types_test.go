package fcdump

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTimestampMatchesDjango(t *testing.T) {
	cases := []struct {
		name string
		in   time.Time
		want string
	}{
		{"zero microseconds drop the fraction",
			time.Date(2022, 1, 30, 18, 21, 22, 0, time.UTC), "2022-01-30T18:21:22Z"},
		{"milliseconds",
			time.Date(2025, 5, 23, 16, 54, 2, 330_000_000, time.UTC), "2025-05-23T16:54:02.330Z"},
		{"microseconds truncate, not round",
			time.Date(2025, 5, 23, 16, 54, 2, 999_999_000, time.UTC), "2025-05-23T16:54:02.999Z"},
		{"sub-millisecond microseconds keep a .000 fraction",
			time.Date(2025, 5, 23, 16, 54, 2, 1_000, time.UTC), "2025-05-23T16:54:02.000Z"},
		{"non-UTC input is converted",
			time.Date(2025, 5, 23, 12, 0, 0, 0, time.FixedZone("x", -4*3600)), "2025-05-23T16:00:00Z"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bs, err := json.Marshal(Timestamp(c.in))
			require.NoError(t, err)
			assert.Equal(t, `"`+c.want+`"`, string(bs))
		})
	}
}

func TestNullsAndEmptyLists(t *testing.T) {
	// A release with every nullable column NULL and no children: the API
	// writes null for each field and [] for each list, never omitting either.
	r := Release{
		ExtIDs: []ReleaseExtID{}, Contribs: []ReleaseContrib{},
		Abstracts: []ReleaseAbstract{}, Citations: []ReleaseRef{},
	}
	bs, err := json.Marshal(r)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(bs, &got))

	for _, k := range []string{"container_id", "extra", "hidden_reason", "hidden_when",
		"original_title", "release_date", "release_year", "refs", "withdrawn_status"} {
		v, ok := got[k]
		assert.True(t, ok, "%s missing", k)
		assert.Nil(t, v, "%s not null", k)
	}
	for _, k := range []string{"extids", "contribs", "abstracts", "citations"} {
		assert.Equal(t, []any{}, got[k], k)
	}
}

func TestEscaping(t *testing.T) {
	// The dump writer turns off HTML escaping; make sure jsonb passed through
	// as RawMessage is compacted but otherwise left alone.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	c := Container{Name: "<Ä & B>"}
	c.Extra = json.RawMessage(`{"a": "<b>",  "n": 1.50}`)
	require.NoError(t, enc.Encode(c))
	assert.Contains(t, buf.String(), `"name":"<Ä & B>"`)
	assert.Contains(t, buf.String(), `"extra":{"a":"<b>","n":1.50}`)
}

// TestAPIShape round-trips real API responses (testdata/api, captured from
// scholar.archive.org) through the dump types. Any field the types lack, or
// render differently, shows up as a difference.
func TestAPIShape(t *testing.T) {
	cases := []struct {
		file string
		into any
		// adjust turns the API document into what the dump should produce.
		adjust func(map[string]any)
	}{
		{"container.json", &Container{}, nil},
		{"creator.json", &Creator{}, nil},
		{"release.json", &Release{}, nil},
		{"webcapture.json", &Webcapture{}, nil},
		{"file.json", &File{}, func(doc map[string]any) {
			// The dump deliberately writes a file's releases as ids only.
			var ids []any
			for _, r := range doc["releases"].([]any) {
				ids = append(ids, map[string]any{"id": r.(map[string]any)["id"]})
			}
			doc["releases"] = ids
		}},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "api", c.file))
			require.NoError(t, err)

			var want map[string]any
			require.NoError(t, json.Unmarshal(raw, &want))
			if c.adjust != nil {
				c.adjust(want)
			}

			require.NoError(t, json.Unmarshal(raw, c.into))
			out, err := json.Marshal(c.into)
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal(out, &got))

			assert.Equal(t, want, got)
		})
	}
}
