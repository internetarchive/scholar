package fcdump

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// A table is exported with its key column first: the entity's own id for a
// parent table, the parent's id for a child table. Child tables put their own
// row id second, which the merge uses to dedupe and order children.
type table struct {
	name string
	key  string
	cols []string
	// parent tables leave out hidden entities at export time.
	filterHidden bool
}

func (t table) selectList() string {
	return t.key + ", " + strings.Join(t.cols, ", ")
}

// copySQL is the COPY statement for one ctid range of t. A negative end means
// the range is open-ended, to pick up pages added after the chunk plan was
// made.
func (t table) copySQL(startPage, endPage int64) string {
	where := fmt.Sprintf("ctid >= '(%d,0)'::tid", startPage)
	if endPage >= 0 {
		where += fmt.Sprintf(" AND ctid < '(%d,0)'::tid", endPage)
	}
	if t.filterHidden {
		where += " AND hidden_when IS NULL"
	}
	return fmt.Sprintf("COPY (SELECT %s FROM %s WHERE %s) TO STDOUT",
		t.selectList(), t.name, where)
}

// Every parent table starts with these, after its id key. decodeCommon reads
// them from columns 0-6.
var commonParentCols = []string{"created", "updated", "extra", "source",
	"hidden_reason", "hidden_when"}

func parentTable(name string, cols ...string) table {
	return table{name: name, key: "id", cols: append(slices.Clone(commonParentCols), cols...),
		filterHidden: true}
}

func childTable(name, key string, cols ...string) table {
	return table{name: name, key: key, cols: append([]string{"id"}, cols...)}
}

// commonColCount is the index of the first entity-specific parent column.
const commonColCount = 7

func decodeCommon(r *row) Common {
	return Common{
		ID:           r.uuid(0),
		Created:      r.ts(1),
		Updated:      r.ts(2),
		Extra:        r.json(3),
		Source:       r.str(4),
		HiddenReason: r.strp(5),
		HiddenWhen:   r.tsp(6),
	}
}

// A family is one entity type: a parent table and the child tables whose rows
// nest inside it. build assembles one entity from its parent row and, for each
// child table in order, that parent's child rows.
type family struct {
	name     string
	outFile  string
	parent   table
	children []table
	build    func(p *row, kids [][]*row) (any, error)
}

// Small families first, so a misconfiguration shows up quickly.
var families = []family{
	{
		name:    "container",
		outFile: "containers.ndjson.zst",
		parent: parentTable("fcapi_container",
			"name", "container_type", "publisher", "issnl", "issne", "issnp", "wikidata_qid"),
		build: buildContainer,
	},
	{
		name:    "creator",
		outFile: "creators.ndjson.zst",
		parent: parentTable("fcapi_creator",
			"display_name", "given_name", "surname", "orcid"),
		build: buildCreator,
	},
	{
		name:    "webcapture",
		outFile: "webcaptures.ndjson.zst",
		parent:  parentTable("fcapi_webcapture", "release_id", "original_url", "captured"),
		children: []table{
			childTable("fcapi_webcaptureurl", "webcapture_id", "url", "rel"),
			childTable("fcapi_webcapturecdx", "webcapture_id", "surt", "captured", "url",
				"mimetype", "status_code", "sha1", "sha256", "size_bytes"),
		},
		build: buildWebcapture,
	},
	{
		name:    "file",
		outFile: "files.ndjson.zst",
		parent: parentTable("fcapi_file",
			"size_bytes", "sha1", "sha256", "md5", "mimetype"),
		children: []table{
			childTable("fcapi_fileurl", "file_id", "rel", "url"),
			childTable("fcapi_releasefile", "file_id", "release_id"),
		},
		build: buildFile,
	},
	{
		name:    "release",
		outFile: "releases.ndjson.zst",
		parent: parentTable("fcapi_release",
			"work_id", "container_id", "title", "original_title", "subtitle", "release_type",
			"release_stage", "release_date", "release_year", "volume", "issue", "pages",
			"number", "version", "publisher", "language", "license_slug", "withdrawn_status",
			"refs"),
		children: []table{
			childTable("fcapi_releaseextid", "release_id", "id_type", "id_value"),
			childTable("fcapi_releasecontrib", "release_id", "creator_id", "raw_name",
				"given_name", "surname", "role", "raw_affiliation", "position", "extra"),
			childTable("fcapi_releaseabstract", "release_id", "sha1", "content", "language",
				"mimetype"),
			childTable("fcapi_releaseref", "release_id", "target_release_id", "position"),
		},
		build: buildRelease,
	},
}

// TypeNames lists the entity types a dump can include, in dump order.
func TypeNames() []string {
	out := make([]string, len(families))
	for i, f := range families {
		out[i] = f.name
	}
	return out
}

func buildContainer(p *row, _ [][]*row) (any, error) {
	c := Container{Common: decodeCommon(p)}
	i := commonColCount
	c.Name = p.str(i)
	c.ContainerType = p.strp(i + 1)
	c.Publisher = p.strp(i + 2)
	c.ISSNL = p.strp(i + 3)
	c.ISSNE = p.strp(i + 4)
	c.ISSNP = p.strp(i + 5)
	c.WikidataQID = p.strp(i + 6)
	return c, p.err
}

func buildCreator(p *row, _ [][]*row) (any, error) {
	c := Creator{Common: decodeCommon(p)}
	i := commonColCount
	c.DisplayName = p.str(i)
	c.GivenName = p.strp(i + 1)
	c.Surname = p.strp(i + 2)
	c.Orcid = p.strp(i + 3)
	return c, p.err
}

func buildWebcapture(p *row, kids [][]*row) (any, error) {
	w := Webcapture{Common: decodeCommon(p)}
	i := commonColCount
	w.ReleaseID = p.uuid(i)
	w.OriginalURL = p.str(i + 1)
	w.Captured = p.ts(i + 2)
	if p.err != nil {
		return nil, p.err
	}

	urls, err := decodeKids(kids[0], func(r *row) WebcaptureURL {
		return WebcaptureURL{WebcaptureID: r.uuid(0), rowID: r.int64(1), URL: r.str(2), Rel: r.str(3)}
	})
	if err != nil {
		return nil, fmt.Errorf("webcapture urls: %w", err)
	}
	cdx, err := decodeKids(kids[1], func(r *row) WebcaptureCDX {
		return WebcaptureCDX{WebcaptureID: r.uuid(0), rowID: r.int64(1), SURT: r.str(2),
			Captured: r.ts(3), URL: r.str(4), MIMEType: r.str(5), StatusCode: r.int16p(6),
			SHA1: r.str(7), SHA256: r.str(8), SizeBytes: r.int64p(9)}
	})
	if err != nil {
		return nil, fmt.Errorf("webcapture cdx: %w", err)
	}

	w.URLs = sortedOrEmpty(urls, func(a, b WebcaptureURL) int { return cmp.Compare(a.rowID, b.rowID) })
	w.CDXLines = sortedOrEmpty(cdx, func(a, b WebcaptureCDX) int { return cmp.Compare(a.rowID, b.rowID) })
	return w, nil
}

func buildFile(p *row, kids [][]*row) (any, error) {
	f := File{Common: decodeCommon(p)}
	i := commonColCount
	f.SizeBytes = p.int64p(i)
	f.SHA1 = p.strp(i + 1)
	f.SHA256 = p.strp(i + 2)
	f.MD5 = p.strp(i + 3)
	f.MIMEType = p.strp(i + 4)
	if p.err != nil {
		return nil, p.err
	}

	urls, err := decodeKids(kids[0], func(r *row) FileURL {
		return FileURL{FileID: r.uuid(0), rowID: r.int64(1), Rel: r.str(2), URL: r.str(3)}
	})
	if err != nil {
		return nil, fmt.Errorf("file urls: %w", err)
	}
	links, err := decodeKids(kids[1], func(r *row) ReleaseIDRef {
		return ReleaseIDRef{ID: r.uuid(2)}
	})
	if err != nil {
		return nil, fmt.Errorf("file releases: %w", err)
	}

	f.URLs = sortedOrEmpty(urls, func(a, b FileURL) int { return cmp.Compare(a.rowID, b.rowID) })
	f.Releases = sortedOrEmpty(links, func(a, b ReleaseIDRef) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	return f, nil
}

func buildRelease(p *row, kids [][]*row) (any, error) {
	r := Release{Common: decodeCommon(p)}
	i := commonColCount
	r.WorkID = p.uuid(i)
	r.ContainerID = p.uuidp(i + 1)
	r.Title = p.str(i + 2)
	r.OriginalTitle = p.strp(i + 3)
	r.Subtitle = p.strp(i + 4)
	r.ReleaseType = p.strp(i + 5)
	r.ReleaseStage = p.strp(i + 6)
	r.ReleaseDate = p.datep(i + 7)
	r.ReleaseYear = p.int16p(i + 8)
	r.Volume = p.strp(i + 9)
	r.Issue = p.strp(i + 10)
	r.Pages = p.strp(i + 11)
	r.Number = p.strp(i + 12)
	r.Version = p.strp(i + 13)
	r.Publisher = p.strp(i + 14)
	r.Language = p.strp(i + 15)
	r.LicenseSlug = p.strp(i + 16)
	r.WithdrawnStatus = p.strp(i + 17)
	r.Refs = p.json(i + 18)
	if p.err != nil {
		return nil, p.err
	}

	extids, err := decodeKids(kids[0], func(k *row) ReleaseExtID {
		return ReleaseExtID{ReleaseID: k.uuid(0), rowID: k.int64(1), IDType: k.str(2), IDValue: k.str(3)}
	})
	if err != nil {
		return nil, fmt.Errorf("extids: %w", err)
	}
	contribs, err := decodeKids(kids[1], func(k *row) ReleaseContrib {
		return ReleaseContrib{ReleaseID: k.uuid(0), rowID: k.int64(1), CreatorID: k.uuidp(2),
			RawName: k.strp(3), GivenName: k.strp(4), Surname: k.strp(5), Role: k.strp(6),
			RawAffiliation: k.strp(7), Position: k.int16p(8), Extra: k.json(9)}
	})
	if err != nil {
		return nil, fmt.Errorf("contribs: %w", err)
	}
	abstracts, err := decodeKids(kids[2], func(k *row) ReleaseAbstract {
		return ReleaseAbstract{ReleaseID: k.uuid(0), rowID: k.int64(1), SHA1: k.str(2),
			Content: k.str(3), Language: k.strp(4), MIMEType: k.strp(5)}
	})
	if err != nil {
		return nil, fmt.Errorf("abstracts: %w", err)
	}
	refs, err := decodeKids(kids[3], func(k *row) ReleaseRef {
		return ReleaseRef{ReleaseID: k.uuid(0), rowID: k.int64(1), TargetReleaseID: k.uuid(2),
			Position: k.int16(3)}
	})
	if err != nil {
		return nil, fmt.Errorf("citations: %w", err)
	}

	r.ExtIDs = sortedOrEmpty(extids, func(a, b ReleaseExtID) int { return cmp.Compare(a.rowID, b.rowID) })
	r.Contribs = sortedOrEmpty(contribs, func(a, b ReleaseContrib) int {
		return cmp.Or(comparePosition(a.Position, b.Position), cmp.Compare(a.rowID, b.rowID))
	})
	r.Abstracts = sortedOrEmpty(abstracts, func(a, b ReleaseAbstract) int { return cmp.Compare(a.rowID, b.rowID) })
	r.Citations = sortedOrEmpty(refs, func(a, b ReleaseRef) int {
		return cmp.Or(cmp.Compare(a.Position, b.Position), cmp.Compare(a.rowID, b.rowID))
	})
	return r, nil
}

func decodeKids[T any](rows []*row, decode func(*row) T) ([]T, error) {
	out := make([]T, 0, len(rows))
	for _, r := range rows {
		t := decode(r)
		if r.err != nil {
			return nil, r.err
		}
		out = append(out, t)
	}
	return out, nil
}

// sortedOrEmpty sorts xs in place and returns it, or an empty non-nil slice
// when there is nothing: the API writes empty lists as [], never null.
func sortedOrEmpty[T any](xs []T, cmpFn func(a, b T) int) []T {
	if len(xs) == 0 {
		return []T{}
	}
	slices.SortFunc(xs, cmpFn)
	return xs
}

// comparePosition orders contrib positions with NULLs last, like Postgres's
// default for ascending order.
func comparePosition(a, b *int16) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	default:
		return cmp.Compare(*a, *b)
	}
}
