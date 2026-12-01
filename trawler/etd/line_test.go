package etd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"git.archive.org/webgroup/scholar/trawler/fatcat2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeFatcat is an in-memory fc2 with the semantics processLine relies on.
type fakeFatcat struct {
	mu       sync.Mutex
	releases map[uuid.UUID]fatcat2.Release
	files    map[uuid.UUID]fatcat2.File
	writes   []string
	failNext error
}

func newFakeFatcat() *fakeFatcat {
	return &fakeFatcat{releases: map[uuid.UUID]fatcat2.Release{}, files: map[uuid.UUID]fatcat2.File{}}
}

func (f *fakeFatcat) addRelease(r fatcat2.Release) fatcat2.Release {
	if r.ID == uuid.Nil {
		r.ID = uuid.New()
	}
	w := uuid.New()
	r.WorkID = &w
	f.releases[r.ID] = r
	return r
}

func (f *fakeFatcat) addFile(fl fatcat2.File) fatcat2.File {
	if fl.ID == uuid.Nil {
		fl.ID = uuid.New()
	}
	f.files[fl.ID] = fl
	return fl
}

func (f *fakeFatcat) err() error {
	err := f.failNext
	f.failNext = nil
	return err
}

func (f *fakeFatcat) LookupRelease(t, v string) (*uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.err(); err != nil {
		return nil, err
	}
	for id, r := range f.releases {
		for _, e := range r.ExternalIDs {
			if e.Type == t && e.Value == v {
				return &id, nil
			}
		}
	}
	return nil, nil
}
func (f *fakeFatcat) GetRelease(id uuid.UUID) (fatcat2.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.releases[id]
	if !ok {
		return r, fmt.Errorf("no release %s", id)
	}
	return r, nil
}
func (f *fakeFatcat) ReleaseFiles(id uuid.UUID) ([]fatcat2.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fatcat2.File
	for _, fl := range f.files {
		if slices.ContainsFunc(fl.Releases, func(r fatcat2.Release) bool { return r.ID == id }) {
			out = append(out, fl)
		}
	}
	return out, nil
}
func (f *fakeFatcat) CreateRelease(r fatcat2.Release) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := uuid.New()
	r.WorkID = &w
	f.releases[r.ID] = r
	f.writes = append(f.writes, "create release")
	return r.ID, nil
}
func (f *fakeFatcat) UpdateRelease(r fatcat2.Release) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases[r.ID] = r
	f.writes = append(f.writes, "update release")
	return nil
}
func (f *fakeFatcat) LookupSha1(s string) (*uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, fl := range f.files {
		if fl.Sha1 == s {
			return &id, nil
		}
	}
	return nil, nil
}
func (f *fakeFatcat) GetFile(id uuid.UUID) (fatcat2.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fl, ok := f.files[id]
	if !ok {
		return fl, fmt.Errorf("no file %s", id)
	}
	fl.URLs = slices.Clone(fl.URLs)
	fl.Releases = slices.Clone(fl.Releases)
	return fl, nil
}
func (f *fakeFatcat) FileReleases(id uuid.UUID) ([]fatcat2.Release, error) {
	fl, err := f.GetFile(id)
	return fl.Releases, err
}
func (f *fakeFatcat) CreateFile(fl fatcat2.File) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[fl.ID] = fl
	f.writes = append(f.writes, "create file")
	return fl.ID, nil
}
func (f *fakeFatcat) UpdateFile(fl fatcat2.File) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[fl.ID] = fl
	f.writes = append(f.writes, "update file")
	return nil
}
func (f *fakeFatcat) AddFileURL(id uuid.UUID, u fatcat2.FileURL) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fl := f.files[id]
	fl.URLs = append(fl.URLs, fatcat2.FileURL{FileID: id, Rel: u.Rel, URL: u.URL})
	f.files[id] = fl
	f.writes = append(f.writes, "add url")
	return true, nil
}

// fakeFetcher serves PDFs by fetch URL; a URL with no entry is a 404.
type fakeFetcher struct {
	mu      sync.Mutex
	pdfs    map[string]Checksums
	errs    map[string]error
	fetched []string
}

func (f *fakeFetcher) Checksums(_ context.Context, u string, w io.Writer) (Checksums, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = append(f.fetched, u)
	if err, ok := f.errs[u]; ok {
		return Checksums{}, err
	}
	c, ok := f.pdfs[u]
	if !ok {
		return Checksums{}, &PermanentFetchError{Reason: "wayback returned 404"}
	}
	if _, err := w.Write(fakePDF(c)); err != nil {
		return Checksums{}, err
	}
	return c, nil
}

// fakePDF is the body the fake fetcher serves for c: c.Size bytes naming its sha1.
func fakePDF(c Checksums) []byte {
	return []byte(fmt.Sprintf("%-*s", c.Size, "%PDF-"+c.Sha1))[:c.Size]
}

// fakeBlobs is an in-memory BlobStore.
type fakeBlobs struct {
	mu   sync.Mutex
	m    map[string][]byte
	puts []string
	err  error
}

func newFakeBlobs() *fakeBlobs { return &fakeBlobs{m: map[string][]byte{}} }

func (b *fakeBlobs) Put(_ context.Context, sha1hex string, r io.Reader, size int64) error {
	if b.err != nil {
		return b.err
	}
	bs, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(bs)) != size {
		return fmt.Errorf("put %d bytes, said %d", len(bs), size)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m[sha1hex] = bs
	b.puts = append(b.puts, sha1hex)
	return nil
}

func (b *fakeBlobs) Has(_ context.Context, sha1hex string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return false, b.err
	}
	_, ok := b.m[sha1hex]
	return ok, nil
}

func (b *fakeBlobs) Get(_ context.Context, sha1hex string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return nil, b.err
	}
	bs, ok := b.m[sha1hex]
	if !ok {
		return nil, errBlobMissing
	}
	return bs, nil
}
func (f *fakeFetcher) Bytes(_ context.Context, u string) ([]byte, error) {
	return []byte("%PDF-1.4 " + u), nil
}

func sums(sha1, wayback string) Checksums {
	return Checksums{Size: 10, Sha1: sha1, Sha256: sha1 + "-256", Md5: sha1 + "-md5", WaybackURL: wayback}
}

func testDeps(fc *fakeFatcat, fe *fakeFetcher) lineDeps {
	return lineDeps{FC: fc, Fetch: fe, Source: "etd-test", Threshold: 0.85}
}

func TestProcessLine_CreatesReleaseAndFile(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	fc, fe := newFakeFatcat(), &fakeFetcher{pdfs: map[string]Checksums{
		rec.Fulltext[0].FetchURL: sums("aaa", rec.Fulltext[0].WaybackURL),
	}}

	res, err := processLine(context.Background(), testDeps(fc, fe), "h0", rec)
	require.NoError(t, err)
	assert.Equal(t, LineIndexing, res.State)
	assert.Equal(t, StatusCreated, res.Outcome.Status)
	assert.Equal(t, []string{"create release", "create file"}, fc.writes)

	require.NotNil(t, res.Job)
	rid := uuid.MustParse(res.Job.ReleaseID)
	rel := fc.releases[rid]
	assert.Equal(t, "etd-test", rel.Source)
	assert.Equal(t, "thesis", rel.Type)

	fid := uuid.MustParse(res.Job.BestFileID)
	fl := fc.files[fid]
	assert.Equal(t, "etd-test", fl.Source)
	assert.Equal(t, "aaa", fl.Sha1)
	assert.Equal(t, []fatcat2.FileURL{{FileID: fid, Rel: "webarchive", URL: rec.Fulltext[0].WaybackURL}}, fl.URLs)
	assert.Equal(t, rid, fl.Releases[0].ID)
	assert.Equal(t, rec.Fulltext[0].FetchURL, res.Job.BestFetchURL)
}

func TestProcessLine_IDMatchFillsBlanksAndSkipsKnownCapture(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	fc, fe := newFakeFatcat(), &fakeFetcher{}
	rel := fc.addRelease(fatcat2.Release{
		Title:       "Whatever fatcat calls it",
		ExternalIDs: []fatcat2.ExternalID{{Type: "hdl", Value: "10554/1457"}},
	})
	fl := fc.addFile(fatcat2.File{
		Sha1:     "known",
		Releases: []fatcat2.Release{rel},
		URLs:     []fatcat2.FileURL{{Rel: "webarchive", URL: rec.Fulltext[0].WaybackURL}},
	})

	res, err := processLine(context.Background(), testDeps(fc, fe), "h0", rec)
	require.NoError(t, err)
	assert.Equal(t, StatusMatchID, res.Outcome.Status)
	assert.Empty(t, fe.fetched, "a capture fatcat already has costs no fetch")
	assert.Equal(t, []string{"update release"}, fc.writes)

	got := fc.releases[rel.ID]
	assert.Equal(t, "Whatever fatcat calls it", got.Title)
	assert.Equal(t, "es", got.Language)
	assert.Contains(t, got.ExternalIDs, fatcat2.ExternalID{Type: "doi", Value: "10.11144/javeriana.10554.1457"})
	assert.Equal(t, []string{fl.ID.String()}, res.Job.FileIDs)
}

// A capture fatcat already has costs no fetch only if the blob store has its
// PDF too; otherwise the metadata stage fetches and stores it, so the index
// stage does not have to go to wayback.
func TestProcessLine_KnownCaptureIsStoredIfMissing(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name      string
		stored    bool
		wantFetch bool
	}{
		{"missing from store", false, true},
		{"already stored", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeFatcat()
			rel := fc.addRelease(fatcat2.Release{Title: rec.Title, ExternalIDs: []fatcat2.ExternalID{{Type: "hdl", Value: "10554/1457"}}})
			fl := fc.addFile(fatcat2.File{Sha1: sha, Releases: []fatcat2.Release{rel},
				URLs: []fatcat2.FileURL{{Rel: "webarchive", URL: rec.Fulltext[0].WaybackURL}}})
			fe := &fakeFetcher{pdfs: map[string]Checksums{rec.Fulltext[0].FetchURL: sums(sha, rec.Fulltext[0].WaybackURL)}}
			blobs := newFakeBlobs()
			if tc.stored {
				blobs.m[sha] = []byte("pdf")
			}
			d := testDeps(fc, fe)
			d.Blobs, d.SpoolDir = blobs, t.TempDir()

			res, err := processLine(context.Background(), d, "h0", rec)
			require.NoError(t, err)
			assert.Equal(t, StatusMatchID, res.Outcome.Status)
			assert.Equal(t, []string{fl.ID.String()}, res.Job.FileIDs)
			assert.Equal(t, sha, res.Job.BestSha1)
			assert.NotContains(t, fc.writes, "update file", "already linked: no file write")
			if tc.wantFetch {
				assert.Equal(t, []string{rec.Fulltext[0].FetchURL}, fe.fetched)
				assert.Equal(t, []string{sha}, blobs.puts)
			} else {
				assert.Empty(t, fe.fetched)
				assert.Empty(t, blobs.puts)
			}
		})
	}
}

func TestProcessLine_IDMatchLinksExistingFileAndAddsURL(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	fc := newFakeFatcat()
	rel := fc.addRelease(fatcat2.Release{Title: "x", ExternalIDs: []fatcat2.ExternalID{{Type: "doi", Value: "10.11144/javeriana.10554.1457"}}})
	// The same work under another release (a preprint, say): titles agree.
	other := fc.addRelease(fatcat2.Release{Title: rec.Title})
	fl := fc.addFile(fatcat2.File{Sha1: "aaa", Releases: []fatcat2.Release{other},
		URLs: []fatcat2.FileURL{{Rel: "web", URL: "http://example.org/a.pdf"}}})
	fe := &fakeFetcher{pdfs: map[string]Checksums{rec.Fulltext[0].FetchURL: sums("aaa", rec.Fulltext[0].WaybackURL)}}

	res, err := processLine(context.Background(), testDeps(fc, fe), "h0", rec)
	require.NoError(t, err)
	assert.Equal(t, StatusMatchID, res.Outcome.Status)
	assert.Contains(t, fc.writes, "update file")

	got := fc.files[fl.ID]
	assert.ElementsMatch(t, []uuid.UUID{other.ID, rel.ID}, []uuid.UUID{got.Releases[0].ID, got.Releases[1].ID})
	assert.Contains(t, got.URLs, fatcat2.FileURL{FileID: fl.ID, Rel: "webarchive", URL: rec.Fulltext[0].WaybackURL})
	assert.Contains(t, got.URLs, fatcat2.FileURL{Rel: "web", URL: "http://example.org/a.pdf"})
}

// Two USP records whose links served the same PDF: the second matched its own
// release by DOI and used to be linked to the first one's file regardless.
func TestProcessLine_IDMatchDoesNotLinkAnotherWorksFile(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	fc := newFakeFatcat()
	fc.addRelease(fatcat2.Release{Title: rec.Title, ExternalIDs: []fatcat2.ExternalID{{Type: "doi", Value: "10.11144/javeriana.10554.1457"}}})
	other := fc.addRelease(fatcat2.Release{Title: "A Completely Different Dissertation About Fish"})
	fl := fc.addFile(fatcat2.File{Sha1: "aaa", Releases: []fatcat2.Release{other}})
	fe := &fakeFetcher{pdfs: map[string]Checksums{rec.Fulltext[0].FetchURL: sums("aaa", rec.Fulltext[0].WaybackURL)}}

	res, err := processLine(context.Background(), testDeps(fc, fe), "h0", rec)
	require.NoError(t, err)
	assert.Equal(t, LineSkipped, res.State)
	assert.Equal(t, StatusMismatch, res.Outcome.Status)
	assert.Nil(t, res.Job)
	assert.Empty(t, fc.writes, "not even the release's blanks are filled")
	assert.Contains(t, res.Outcome.Detail, other.ID.String())
	assert.Equal(t, []fatcat2.Release{other}, fc.files[fl.ID].Releases)
}

// A file already on the matched release is left alone even if it is also on
// a release with another title: that link predates this line.
func TestProcessLine_IDMatchKeepsFileAlreadyOnRelease(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	fc := newFakeFatcat()
	rel := fc.addRelease(fatcat2.Release{Title: rec.Title, ExternalIDs: []fatcat2.ExternalID{{Type: "doi", Value: "10.11144/javeriana.10554.1457"}}})
	other := fc.addRelease(fatcat2.Release{Title: "A Completely Different Dissertation About Fish"})
	fl := fc.addFile(fatcat2.File{Sha1: "aaa", Releases: []fatcat2.Release{rel, other}})
	fe := &fakeFetcher{pdfs: map[string]Checksums{rec.Fulltext[0].FetchURL: sums("aaa", rec.Fulltext[0].WaybackURL)}}

	res, err := processLine(context.Background(), testDeps(fc, fe), "h0", rec)
	require.NoError(t, err)
	assert.Equal(t, StatusMatchID, res.Outcome.Status)
	assert.Equal(t, []string{fl.ID.String()}, res.Job.FileIDs)
}

func TestProcessLine_Sha1MatchWithAgreeingTitle(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[2] // no ID in fatcat; three PDFs
	fc := newFakeFatcat()
	rel := fc.addRelease(fatcat2.Release{Title: rec.Title + "."})
	fe := &fakeFetcher{pdfs: map[string]Checksums{}}
	for i, f := range rec.Fulltext {
		fe.pdfs[f.FetchURL] = sums(fmt.Sprintf("sha%d", i), fmt.Sprintf("https://web.archive.org/web/2020010100000%d/x", i))
	}
	fl := fc.addFile(fatcat2.File{Sha1: "sha2", Releases: []fatcat2.Release{rel}})

	res, err := processLine(context.Background(), testDeps(fc, fe), "h2", rec)
	require.NoError(t, err)
	assert.Equal(t, StatusMatchSha, res.Outcome.Status)
	assert.Equal(t, rel.ID.String(), res.Job.ReleaseID)
	assert.InDelta(t, 1.0, res.Outcome.Score, 0.001)
	assert.Len(t, res.Job.FileIDs, 3)
	assert.Contains(t, res.Job.FileIDs, fl.ID.String())
	assert.NotContains(t, fc.writes, "create release")
	// The exact capture ranks first, so it is the one indexed.
	assert.Equal(t, rec.Fulltext[2].FetchURL, res.Job.BestFetchURL)
}

func TestProcessLine_Sha1TitleMismatchWritesNothing(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[2]
	fc := newFakeFatcat()
	rel := fc.addRelease(fatcat2.Release{Title: "A Completely Different Dissertation About Fish"})
	fc.addFile(fatcat2.File{Sha1: "sha1", Releases: []fatcat2.Release{rel}})
	fe := &fakeFetcher{pdfs: map[string]Checksums{}}
	for i, f := range rec.Fulltext {
		fe.pdfs[f.FetchURL] = sums(fmt.Sprintf("sha%d", i), "")
	}

	res, err := processLine(context.Background(), testDeps(fc, fe), "h2", rec)
	require.NoError(t, err)
	assert.Equal(t, LineSkipped, res.State)
	assert.Equal(t, StatusMismatch, res.Outcome.Status)
	assert.Nil(t, res.Job)
	assert.Empty(t, fc.writes, "a mismatch writes nothing, even for the line's new PDFs")
	assert.Contains(t, res.Outcome.Detail, rel.ID.String())
	assert.Less(t, res.Outcome.Score, 0.85)
}

func TestProcessLine_DuplicatePDFsBecomeOneFile(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[2]
	fc := newFakeFatcat()
	fe := &fakeFetcher{pdfs: map[string]Checksums{}}
	for i, f := range rec.Fulltext {
		fe.pdfs[f.FetchURL] = sums("same", fmt.Sprintf("https://web.archive.org/web/2020010100000%d/x", i))
	}

	res, err := processLine(context.Background(), testDeps(fc, fe), "h2", rec)
	require.NoError(t, err)
	require.Len(t, res.Job.FileIDs, 1)
	assert.Len(t, fc.files[uuid.MustParse(res.Job.FileIDs[0])].URLs, 3)
}

func TestProcessLine_UnusablePDFs(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[2]
	fc := newFakeFatcat()

	// Some entries 404: the rest are ingested and the detail says so.
	fe := &fakeFetcher{pdfs: map[string]Checksums{rec.Fulltext[2].FetchURL: sums("ok", "https://web.archive.org/web/20200101000000/x")}}
	res, err := processLine(context.Background(), testDeps(fc, fe), "h2", rec)
	require.NoError(t, err)
	assert.Equal(t, StatusCreated, res.Outcome.Status)
	assert.Contains(t, res.Outcome.Detail, "2 entries unusable")

	// All of them: rejected, nothing written.
	fc = newFakeFatcat()
	res, err = processLine(context.Background(), testDeps(fc, &fakeFetcher{}), "h2", rec)
	require.NoError(t, err)
	assert.Equal(t, LineRejected, res.State)
	assert.Empty(t, fc.writes)
}

func TestProcessLine_TransientErrorsAreErrors(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	fc := newFakeFatcat()
	fe := &fakeFetcher{errs: map[string]error{rec.Fulltext[0].FetchURL: errors.New("wayback returned 503")}}
	_, err := processLine(context.Background(), testDeps(fc, fe), "h0", rec)
	assert.Error(t, err)

	fc.failNext = errors.New("fc2 is down")
	_, err = processLine(context.Background(), testDeps(fc, &fakeFetcher{}), "h0", rec)
	assert.ErrorContains(t, err, "fc2 is down")
	assert.Empty(t, fc.writes)
}

func TestProcessLine_Rejections(t *testing.T) {
	recs, _ := sampleRecords(t)
	fc := newFakeFatcat()

	res, err := processLine(context.Background(), testDeps(fc, &fakeFetcher{}), "h3", recs[3])
	require.NoError(t, err)
	assert.Equal(t, LineRejected, res.State)
	assert.Contains(t, res.Outcome.Detail, "withdrawn")

	// No title and nothing in fatcat to attach to.
	rec := recs[1]
	fe := &fakeFetcher{pdfs: map[string]Checksums{rec.Fulltext[0].FetchURL: sums("t", "")}}
	res, err = processLine(context.Background(), testDeps(fc, fe), "h1", rec)
	require.NoError(t, err)
	assert.Equal(t, LineRejected, res.State)
	assert.Contains(t, res.Outcome.Detail, "no title")
	assert.Empty(t, fc.writes)

	// Same untitled record, but its DOI is in fatcat: fine.
	fc.addRelease(fatcat2.Release{Title: "Zur Theorie der Abbildungen", ExternalIDs: []fatcat2.ExternalID{{Type: "doi", Value: "10.1007/bf01702717"}}})
	res, err = processLine(context.Background(), testDeps(fc, fe), "h1", rec)
	require.NoError(t, err)
	assert.Equal(t, StatusMatchID, res.Outcome.Status)
}

func TestProcessLine_DryRunWritesNothing(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	fc := newFakeFatcat()
	fe := &fakeFetcher{pdfs: map[string]Checksums{rec.Fulltext[0].FetchURL: sums("aaa", "")}}
	d := testDeps(fc, fe)
	d.DryRun = true

	res, err := processLine(context.Background(), d, "h0", rec)
	require.NoError(t, err)
	assert.Equal(t, StatusCreated, res.Outcome.Status)
	assert.Empty(t, fc.writes)
	assert.Empty(t, fc.releases)
}

// Every distinct PDF a line downloads lands in the blob store once, and the
// index job names the best one's sha1 so the index stage can read it back.
func TestProcessLine_StoresEachDistinctPDFOnce(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[2]
	require.Len(t, rec.Fulltext, 3)
	fe := &fakeFetcher{pdfs: map[string]Checksums{}}
	for i, f := range rec.Fulltext {
		sha := "same"
		if i == 2 {
			sha = "other"
		}
		fe.pdfs[f.FetchURL] = sums(sha, fmt.Sprintf("https://web.archive.org/web/2020010100000%d/x", i))
	}
	d := testDeps(newFakeFatcat(), fe)
	blobs := newFakeBlobs()
	d.Blobs, d.SpoolDir = blobs, t.TempDir()

	res, err := processLine(context.Background(), d, "h2", rec)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"same", "other"}, blobs.puts, "a PDF seen twice in a line is stored once")
	assert.Equal(t, fakePDF(fe.pdfs[rec.Fulltext[0].FetchURL]), blobs.m["same"])
	require.NotNil(t, res.Job)
	assert.Contains(t, []string{"same", "other"}, res.Job.BestSha1)

	left, err := os.ReadDir(d.SpoolDir)
	require.NoError(t, err)
	assert.Empty(t, left, "spool files are removed")
}

// A store that will not take the PDF fails the line (to be retried), rather
// than queueing an index job that would have to go back to wayback.
func TestProcessLine_StoreFailureIsAnError(t *testing.T) {
	recs, _ := sampleRecords(t)
	rec := recs[0]
	fc := newFakeFatcat()
	d := testDeps(fc, &fakeFetcher{pdfs: map[string]Checksums{rec.Fulltext[0].FetchURL: sums("aaa", "")}})
	blobs := newFakeBlobs()
	blobs.err = errors.New("seaweed down")
	d.Blobs, d.SpoolDir = blobs, t.TempDir()

	_, err := processLine(context.Background(), d, "h0", rec)
	assert.ErrorContains(t, err, "seaweed down")
	assert.Empty(t, fc.writes, "nothing written to fatcat before the PDF is safe")
}
