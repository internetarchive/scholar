// Package fcdump writes NDJSON dumps of fatcat2 entities read straight from
// fatcat's Postgres database.
//
// Each line is shaped like the fatcat2 API's response for that entity (see
// djscholar/src/djscholar/fcapi/views.py), with one deliberate exception: a
// file's releases are written as bare {"id": ...} objects rather than full
// releases. See docs/plans/fcdump.md.
//
// The types here are read-only mirrors of the API schemas. They are kept
// separate from the fatcat2 package's structs on purpose: those are used for
// GET-modify-PUT, and growing them a hidden_when field would let a PUT un-hide
// an entity.
package fcdump

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Timestamp is a timestamptz rendered the way the API renders it. The API's
// JSON encoder is Django's DjangoJSONEncoder, which writes UTC times with a Z
// suffix and truncates (not rounds) microseconds to milliseconds -- and drops
// the fractional part entirely when the microseconds are zero.
type Timestamp time.Time

const (
	tsLayoutWhole  = "2006-01-02T15:04:05Z"
	tsLayoutMillis = "2006-01-02T15:04:05.000Z"
)

func (t Timestamp) String() string {
	tt := time.Time(t).UTC()
	// Python datetimes carry microseconds; Postgres stores microseconds. A
	// time with only sub-microsecond nanoseconds can't come from the DB, but
	// compare at microsecond precision to match Python's `if o.microsecond`.
	if tt.Nanosecond()/1000 == 0 {
		return tt.Format(tsLayoutWhole)
	}
	// .000 in a Go layout truncates, which is what Django does.
	return tt.Format(tsLayoutMillis)
}

func (t Timestamp) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.String())
}

func (t *Timestamp) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	tt, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return fmt.Errorf("bad timestamp %q: %w", s, err)
	}
	*t = Timestamp(tt)
	return nil
}

// Date is a Postgres date rendered as YYYY-MM-DD.
type Date time.Time

const dateLayout = "2006-01-02"

func (d Date) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Time(d).Format(dateLayout))
}

func (d *Date) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	tt, err := time.Parse(dateLayout, s)
	if err != nil {
		return fmt.Errorf("bad date %q: %w", s, err)
	}
	*d = Date(tt)
	return nil
}

// Common holds the columns every entity has, in the order the API emits them
// (after any entity-specific leading fields). Nullable columns are pointers or
// json.RawMessage so that NULL comes out as JSON null rather than being
// omitted -- the API never omits a field.
type Common struct {
	ID           uuid.UUID       `json:"id"`
	Created      Timestamp       `json:"created"`
	Updated      Timestamp       `json:"updated"`
	Extra        json.RawMessage `json:"extra"`
	Source       string          `json:"source"`
	HiddenReason *string         `json:"hidden_reason"`
	// HiddenWhen is always null in a dump, since hidden rows are excluded. It
	// is kept so lines have the API's shape.
	HiddenWhen *Timestamp `json:"hidden_when"`
}

// Container mirrors the API's Container schema.
type Container struct {
	Common
	Name          string  `json:"name"`
	ContainerType *string `json:"container_type"`
	Publisher     *string `json:"publisher"`
	ISSNL         *string `json:"issnl"`
	ISSNE         *string `json:"issne"`
	ISSNP         *string `json:"issnp"`
	WikidataQID   *string `json:"wikidata_qid"`
}

// Creator mirrors the API's Creator schema.
type Creator struct {
	Common
	DisplayName string  `json:"display_name"`
	GivenName   *string `json:"given_name"`
	Surname     *string `json:"surname"`
	Orcid       *string `json:"orcid"`
}

// ReleaseExtID mirrors ReleaseExtIdSchema.
type ReleaseExtID struct {
	ReleaseID uuid.UUID `json:"release_id"`
	IDType    string    `json:"id_type"`
	IDValue   string    `json:"id_value"`

	rowID int64
}

// ReleaseContrib mirrors ReleaseContribSchema.
type ReleaseContrib struct {
	ReleaseID      uuid.UUID       `json:"release_id"`
	CreatorID      *uuid.UUID      `json:"creator_id"`
	RawName        *string         `json:"raw_name"`
	GivenName      *string         `json:"given_name"`
	Surname        *string         `json:"surname"`
	Role           *string         `json:"role"`
	RawAffiliation *string         `json:"raw_affiliation"`
	Position       *int16          `json:"position"`
	Extra          json.RawMessage `json:"extra"`

	rowID int64
}

// ReleaseAbstract mirrors ReleaseAbstractSchema.
type ReleaseAbstract struct {
	ReleaseID uuid.UUID `json:"release_id"`
	SHA1      string    `json:"sha1"`
	Content   string    `json:"content"`
	Language  *string   `json:"language"`
	MIMEType  *string   `json:"mimetype"`

	rowID int64
}

// ReleaseRef mirrors ReleaseRefSchema (a release's "citations").
type ReleaseRef struct {
	ReleaseID       uuid.UUID `json:"release_id"`
	TargetReleaseID uuid.UUID `json:"target_release_id"`
	Position        int16     `json:"position"`

	rowID int64
}

// Release mirrors ReleaseSchema. The field order follows the API, which puts
// the foreign keys and nested lists before the common fields.
type Release struct {
	WorkID      uuid.UUID         `json:"work_id"`
	ContainerID *uuid.UUID        `json:"container_id"`
	ExtIDs      []ReleaseExtID    `json:"extids"`
	Contribs    []ReleaseContrib  `json:"contribs"`
	Abstracts   []ReleaseAbstract `json:"abstracts"`
	Citations   []ReleaseRef      `json:"citations"`
	Common
	Title           string          `json:"title"`
	OriginalTitle   *string         `json:"original_title"`
	Subtitle        *string         `json:"subtitle"`
	ReleaseType     *string         `json:"release_type"`
	ReleaseStage    *string         `json:"release_stage"`
	ReleaseDate     *Date           `json:"release_date"`
	ReleaseYear     *int16          `json:"release_year"`
	Volume          *string         `json:"volume"`
	Issue           *string         `json:"issue"`
	Pages           *string         `json:"pages"`
	Number          *string         `json:"number"`
	Version         *string         `json:"version"`
	Publisher       *string         `json:"publisher"`
	Language        *string         `json:"language"`
	LicenseSlug     *string         `json:"license_slug"`
	WithdrawnStatus *string         `json:"withdrawn_status"`
	Refs            json.RawMessage `json:"refs"`
}

// FileURL mirrors FileURLSchema.
type FileURL struct {
	FileID uuid.UUID `json:"file_id"`
	Rel    string    `json:"rel"`
	URL    string    `json:"url"`

	rowID int64
}

// ReleaseIDRef stands in for a full release inside a file line.
type ReleaseIDRef struct {
	ID uuid.UUID `json:"id"`
}

// File mirrors FileSchema, except that Releases holds only release IDs. They
// are not checked against the release table, so they may name hidden
// releases.
type File struct {
	Releases []ReleaseIDRef `json:"releases"`
	URLs     []FileURL      `json:"urls"`
	Common
	SizeBytes *int64  `json:"size_bytes"`
	SHA1      *string `json:"sha1"`
	SHA256    *string `json:"sha256"`
	MD5       *string `json:"md5"`
	MIMEType  *string `json:"mimetype"`
}

// WebcaptureURL mirrors WebcaptureURLSchema.
type WebcaptureURL struct {
	WebcaptureID uuid.UUID `json:"webcapture_id"`
	URL          string    `json:"url"`
	Rel          string    `json:"rel"`

	rowID int64
}

// WebcaptureCDX mirrors WebcaptureCDXSchema.
type WebcaptureCDX struct {
	WebcaptureID uuid.UUID `json:"webcapture_id"`
	SURT         string    `json:"surt"`
	Captured     Timestamp `json:"captured"`
	URL          string    `json:"url"`
	MIMEType     string    `json:"mimetype"`
	StatusCode   *int16    `json:"status_code"`
	SHA1         string    `json:"sha1"`
	SHA256       string    `json:"sha256"`
	SizeBytes    *int64    `json:"size_bytes"`

	rowID int64
}

// Webcapture mirrors WebcaptureSchema.
type Webcapture struct {
	ReleaseID uuid.UUID       `json:"release_id"`
	URLs      []WebcaptureURL `json:"urls"`
	CDXLines  []WebcaptureCDX `json:"cdx_lines"`
	Common
	OriginalURL string    `json:"original_url"`
	Captured    Timestamp `json:"captured"`
}
