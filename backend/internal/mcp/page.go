package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"personal-crm/backend/internal/repository"

	"github.com/google/uuid"
)

const (
	defaultPageSize = 10
	maxPageSize     = 25
	maxListText     = 2000
)

// PageInput is the paging part of a list tool's input. The schema refuses a
// limit below 1; Size gives the limit the tool applies. Cursor is opaque to
// the agent: it is a page's NextCursor, passed back unchanged.
type PageInput struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"Items per page, 1 to 25; default 10."`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page; omit for the first page."`
}

// Size is the number of items the page holds at most: 10 when no limit was
// given, and 25 when the limit exceeds 25 (spec "Pagination").
func (p PageInput) Size() int {
	switch {
	case p.Limit <= 0:
		return defaultPageSize
	case p.Limit > maxPageSize:
		return maxPageSize
	default:
		return p.Limit
	}
}

// After is the keyset position the page continues after: nil for the first
// page. A cursor that is not a KeysetCursor is refused as a tool error naming
// tool, the list tool that takes it.
func (p PageInput) After(tool string) (*repository.Keyset, error) {
	if p.Cursor == "" {
		return nil, nil
	}
	k, err := parseKeysetCursor(p.Cursor)
	// best-effort: the parse error says nothing the agent can act on; the tool error tells it what to pass.
	if err != nil {
		return nil, &ToolError{Code: "invalid_cursor", Message: fmt.Sprintf("cursor is not a next_cursor from %s. Pass one unchanged with the same arguments, or omit cursor for the first page.", tool)}
	}
	return &k, nil
}

// keysetCursor is what a keyset page's next_cursor encodes: the page's last
// row, which the next page continues after by (created_at, id).
type keysetCursor struct {
	CreatedAt time.Time `json:"t"`
	ID        uuid.UUID `json:"id"`
}

// KeysetCursor encodes a keyset page's position as its next_cursor, the one
// encoding every keyset list tool uses.
func KeysetCursor(k repository.Keyset) string {
	b, err := json.Marshal(keysetCursor(k))
	if err != nil {
		panic(err) // a time and a UUID always encode
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseKeysetCursor(s string) (repository.Keyset, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return repository.Keyset{}, err
	}
	var c keysetCursor
	if err := json.Unmarshal(b, &c); err != nil {
		return repository.Keyset{}, err
	}
	return repository.Keyset(c), nil
}

// Page is one page of a list tool's result. NextCursor is empty on the last
// page.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// Text is a text field of a list item, cut short when it is long.
type Text struct {
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ListText returns s whole when it holds at most 2,000 characters, and
// otherwise its first 2,000 characters with Truncated set (spec
// "Pagination").
func ListText(s string) Text {
	runes := 0
	for i := range s {
		if runes == maxListText {
			return Text{Text: s[:i], Truncated: true}
		}
		runes++
	}
	return Text{Text: s}
}

// SourceRef is the reference a row an MCP call writes carries to that call:
// mcp:<call id>. It is the only producer of the format.
func SourceRef(callID uuid.UUID) string {
	return "mcp:" + callID.String()
}

// EncodeOffset returns the opaque cursor of a list tool that pages by
// offset: the number of items before the next page.
func EncodeOffset(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

// DecodeOffset reads an offset EncodeOffset returned. The offset is below
// 2^30, so it and the page after it fit the int32 a query takes. An error
// means the agent passed something other than a next_cursor, unchanged.
func DecodeOffset(cursor string) (int, error) {
	b, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, err
	}
	offset, err := strconv.ParseUint(string(b), 10, 30)
	if err != nil {
		return 0, err
	}
	return int(offset), nil
}

// EncodeCursor returns the opaque cursor that names position, the point a
// list tool's next page starts after.
func EncodeCursor(position any) string {
	b, err := json.Marshal(position)
	if err != nil {
		panic("mcp: encode cursor: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reads into position a cursor EncodeCursor returned. An error
// means the agent passed something other than a next_cursor, unchanged.
func DecodeCursor(cursor string, position any) error {
	b, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(position)
}
